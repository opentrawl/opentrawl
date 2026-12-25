package cli

import (
	"context"
	"errors"
	"time"

	"github.com/opentrawl/opentrawl/trawl/internal/federation"
	"github.com/opentrawl/opentrawl/trawlkit"
	cklog "github.com/opentrawl/opentrawl/trawlkit/log"
	federationcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (r *Runtime) federationStatusTrawlers(installedTrawlers []InstalledTrawler) []federation.StatusTrawler {
	trawlers := make([]federation.StatusTrawler, 0, len(installedTrawlers))
	for _, installedTrawler := range installedTrawlers {
		installedTrawler := installedTrawler
		manifest := cloneRegisteredTrawlerManifest(installedTrawler.RegisteredTrawlerManifest)
		if installedTrawler.TrawlerDiscoveryError != nil {
			trawlers = append(trawlers, federation.StatusTrawler{Manifest: manifest, Run: func(context.Context) (*status.TrawlerStatusResponse, *federationcontract.TrawlerOperationFailure) {
				return nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_STATUS, installedTrawler.TrawlerDiscoveryError)
			}})
			continue
		}
		if !supportsSharedTrawlerOperation(installedTrawler, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_STATUS) {
			continue
		}
		trawlers = append(trawlers, federation.StatusTrawler{Manifest: manifest, Run: func(ctx context.Context) (*status.TrawlerStatusResponse, *federationcontract.TrawlerOperationFailure) {
			if installedTrawler.Trawler == nil {
				return nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_STATUS, errors.New("status command has no trawler"))
			}
			statusResponse, err := r.trawlerExecutor().Status(ctx, installedTrawler.Trawler)
			if isTimeoutError(err) {
				err = context.DeadlineExceeded
			}
			if err != nil {
				return nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_STATUS, err)
			}
			if archiveStatus := statusResponse.GetTrawlerArchiveStatus(); archiveStatus != nil {
				if archiveStatus.GetSourceAppSyncLiveness() == status.SourceAppSyncLiveness_SOURCE_APP_SYNC_LIVENESS_UNSPECIFIED {
					archiveStatus.SourceAppSyncLiveness = sourceAppSyncLivenessForManifest(manifest)
				}
				if archiveStatus.GetFirstConsecutiveArchiveUpdateFailureTime() == nil &&
					archiveStatusWouldOtherwiseReportWorking(archiveStatus) {
					if failedSince, logErr := r.firstConsecutiveArchiveUpdateFailureTime(manifest); logErr == nil && !failedSince.IsZero() {
						archiveStatus.FirstConsecutiveArchiveUpdateFailureTime = timestamppb.New(failedSince)
					}
				}
			}
			return statusResponse, nil
		}})
	}
	return trawlers
}

func archiveStatusWouldOtherwiseReportWorking(archiveStatus *status.TrawlerArchiveStatus) bool {
	if !archiveStatus.GetTrawlerArchiveCanAnswerCurrentCommands() {
		return false
	}
	switch archiveStatus.GetArchiveLiveSyncCredentialStatus() {
	case status.ArchiveLiveSyncCredentialStatus_ARCHIVE_LIVE_SYNC_CREDENTIAL_STATUS_REQUIRES_SIGNED_APP,
		status.ArchiveLiveSyncCredentialStatus_ARCHIVE_LIVE_SYNC_CREDENTIAL_STATUS_NOT_CONNECTED:
		return false
	case status.ArchiveLiveSyncCredentialStatus_ARCHIVE_LIVE_SYNC_CREDENTIAL_STATUS_UNSPECIFIED,
		status.ArchiveLiveSyncCredentialStatus_ARCHIVE_LIVE_SYNC_CREDENTIAL_STATUS_NOT_APPLICABLE,
		status.ArchiveLiveSyncCredentialStatus_ARCHIVE_LIVE_SYNC_CREDENTIAL_STATUS_AVAILABLE:
	}
	return archiveStatus.GetSourceAppSyncLiveness() != status.SourceAppSyncLiveness_SOURCE_APP_SYNC_LIVENESS_SOURCE_APP_NOT_RUNNING
}

func (r *Runtime) firstConsecutiveArchiveUpdateFailureTime(manifest *federationcontract.RegisteredTrawlerManifest) (time.Time, error) {
	root, err := trawlkit.ResolveStateRoot(r.stateRoot)
	if err != nil {
		return time.Time{}, err
	}
	owner, err := cklog.NewRegisteredTrawlerLogOwner(manifest.GetRegisteredTrawler())
	if err != nil {
		return time.Time{}, err
	}
	reader, err := cklog.NewReader(root, owner)
	if err != nil {
		return time.Time{}, err
	}
	return reader.FirstConsecutiveArchiveUpdateFailureTime()
}

func (r *Runtime) federationSearchTrawlers(installedTrawlers []InstalledTrawler) []federation.SearchTrawler {
	trawlers := make([]federation.SearchTrawler, 0, len(installedTrawlers))
	for _, installedTrawler := range installedTrawlers {
		installedTrawler := installedTrawler
		manifest := cloneRegisteredTrawlerManifest(installedTrawler.RegisteredTrawlerManifest)
		if installedTrawler.TrawlerDiscoveryError != nil {
			trawlers = append(trawlers, federation.SearchTrawler{Manifest: manifest, Run: func(context.Context, trawlkit.Query) (*search.TrawlerSearchResponse, []trawlkit.CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, *federationcontract.TrawlerOperationFailure) {
				return nil, nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_SEARCH, installedTrawler.TrawlerDiscoveryError)
			}})
			continue
		}
		if !supportsSharedTrawlerOperation(installedTrawler, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_SEARCH) {
			continue
		}
		trawlers = append(trawlers, federation.SearchTrawler{Manifest: manifest, Run: func(ctx context.Context, query trawlkit.Query) (*search.TrawlerSearchResponse, []trawlkit.CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, *federationcontract.TrawlerOperationFailure) {
			result, localShortReferencesByCanonicalRecordReference, err := r.trawlerExecutor().Search(ctx, installedTrawler.Trawler, query)
			if isTimeoutError(err) {
				err = context.DeadlineExceeded
			}
			if err != nil {
				return nil, nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_SEARCH, err)
			}
			return result, localShortReferencesByCanonicalRecordReference, nil
		}})
	}
	return trawlers
}

func (r *Runtime) federationOpenTrawlers(installedTrawlers []InstalledTrawler) []federation.OpenTrawler {
	trawlers := make([]federation.OpenTrawler, 0, len(installedTrawlers))
	for _, installedTrawler := range installedTrawlers {
		installedTrawler := installedTrawler
		manifest := cloneRegisteredTrawlerManifest(installedTrawler.RegisteredTrawlerManifest)
		if installedTrawler.TrawlerDiscoveryError != nil {
			trawlers = append(trawlers, federation.OpenTrawler{Manifest: manifest, Run: func(
				context.Context,
				*trawlkit.LocalTrawlerShortReference,
				*trawlkit.RecordAnchorIdentifier,
			) (*open.OpenRecord, *federationcontract.TrawlerOperationFailure) {
				return nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN, installedTrawler.TrawlerDiscoveryError)
			}})
			continue
		}
		if !supportsSharedTrawlerOperation(installedTrawler, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN) {
			continue
		}
		trawlers = append(trawlers, federation.OpenTrawler{Manifest: manifest, Run: func(
			ctx context.Context,
			localShortReference *trawlkit.LocalTrawlerShortReference,
			recordAnchor *trawlkit.RecordAnchorIdentifier,
		) (*open.OpenRecord, *federationcontract.TrawlerOperationFailure) {
			record, err := r.trawlerExecutor().OpenRecord(
				ctx,
				installedTrawler.Trawler,
				localShortReference,
				recordAnchor,
			)
			if isTimeoutError(err) {
				err = context.DeadlineExceeded
			}
			if err != nil {
				return nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN, err)
			}
			if openedPersonRecord := record.GetPersonRecord(); openedPersonRecord != nil {
				personMatchResponse, err := r.trawlerExecutor().Who(ctx, installedTrawler.Trawler,
					trawlkit.CanonicalArchiveRecordReferenceText(record.GetCanonicalRecordReference()))
				if err != nil {
					return nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN, err)
				}
				openedPersonCandidates := whoCandidatesFromMatches(personMatchResponse, "")
				if len(openedPersonCandidates) != 1 {
					return nil, federation.FailureForError(manifest, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN,
						errors.New("opened person reference must resolve to one person"))
				}
				// A source that cannot answer keeps the count Contacts stored.
				r.logFederationOutcomes(r.readPersonMessageCountsFromTrawlers(installedTrawlers, openedPersonCandidates), nil)
				openedPersonRecord.MessageCountInvolvingPersonAcrossTrawlers = uint64(openedPersonCandidates[0].MessageCountInvolvingPerson)
				openedPersonRecord.PersonMessageCountsFromTrawlerArchives = personMessageCountsWithTrawlerDisplayNames(
					openedPersonCandidates[0].PersonMessageCountsFromTrawlerArchives,
					trawlerDisplayNamesByIdentity(installedTrawlers),
				)
			}
			return record, nil
		}})
	}
	return trawlers
}

func cloneRegisteredTrawlerManifest(manifest *federationcontract.RegisteredTrawlerManifest) *federationcontract.RegisteredTrawlerManifest {
	if manifest == nil {
		return &federationcontract.RegisteredTrawlerManifest{}
	}
	return proto.Clone(manifest).(*federationcontract.RegisteredTrawlerManifest)
}
