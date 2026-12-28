package cli

import (
	"context"
	"time"

	"github.com/opentrawl/opentrawl/trawl/internal/federation"
	"github.com/opentrawl/opentrawl/trawlkit"
	federationcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

const appStatusTimeout = 2 * time.Second

func (r *Runtime) appStatusResponse(
	ctx context.Context,
	registeredTrawlerManifestSnapshot registeredTrawlerManifestSnapshot,
) *federationcontract.FederatedTrawlerStatusOperation {
	statusCtx, cancel := context.WithTimeout(ctx, appStatusTimeout)
	defer cancel()
	response := federation.Status(
		statusCtx,
		r.federationStatusTrawlers(registeredTrawlerManifestSnapshot.installedTrawlers),
	)
	response.KeepSourceAppsRunningForAutomaticUpdates = r.keepSourceAppsRunningForAutomaticUpdates()
	// Separate timeout from statusCtx so slow trawlers cannot starve the
	// weekly-count query, while still bounding SQLite reads if the index blocks.
	weeklyHistoryCtx, cancelWeeklyHistory := context.WithTimeout(ctx, appStatusTimeout)
	defer cancelWeeklyHistory()
	r.attachIndexedWeeklyHistoriesToStatus(weeklyHistoryCtx, response)
	if registeredTrawlerManifestSnapshot.registeredTrawlerCatalogConstructionError == nil {
		response.RegisteredTrawlerCatalog =
			registeredTrawlerManifestSnapshot.registeredTrawlerCatalogEntries
		enableAutomaticPluginUpdates(response)
		return response
	}
	response.OperationFailures = append(response.OperationFailures, &federationcontract.TrawlerOperationFailure{
		FailedTrawler:                trawlkit.NewRegisteredTrawlerIdentity("catalog"),
		RegisteredTrawlerDisplayName: "OpenTrawl",
		FailureCode:                  federationcontract.FailureCode_FAILURE_CODE_INTERNAL,
		FailureMessage:               registeredTrawlerManifestSnapshot.registeredTrawlerCatalogConstructionError.Error(),
	})
	response.Outcome = federation.OutcomeForCounts(len(response.TrawlerStatusResults), len(response.OperationFailures))
	return response
}

// A standalone plugin stays visible for setup. Its first successful import
// allows the Mac to refresh it, unless the source reports missing credentials.
func enableAutomaticPluginUpdates(response *federationcontract.FederatedTrawlerStatusOperation) {
	pending := make(map[string]*federationcontract.RegisteredTrawlerCatalogEntry)
	for _, entry := range response.GetRegisteredTrawlerCatalog() {
		if !entry.GetRegisteredTrawlerIsEnabled() {
			pending[trawlkit.RegisteredTrawlerIdentityText(entry.GetRegisteredTrawlerManifest().GetRegisteredTrawler())] = entry
		}
	}
	for _, result := range response.GetTrawlerStatusResults() {
		entry := pending[trawlkit.RegisteredTrawlerIdentityText(result.GetRegisteredTrawler())]
		if entry == nil {
			continue
		}
		archive := result.GetTrawlerStatusResponse().GetTrawlerArchiveStatus()
		credentials := archive.GetArchiveLiveSyncCredentialStatus()
		entry.RegisteredTrawlerIsEnabled = archive.GetLastSuccessfullyCompletedArchiveUpdateTime() != nil &&
			credentials != status.ArchiveLiveSyncCredentialStatus_ARCHIVE_LIVE_SYNC_CREDENTIAL_STATUS_NOT_CONNECTED &&
			credentials != status.ArchiveLiveSyncCredentialStatus_ARCHIVE_LIVE_SYNC_CREDENTIAL_STATUS_REQUIRES_SIGNED_APP
	}
}

func (r *Runtime) appSearchResponse(
	ctx context.Context,
	trawlers []InstalledTrawler,
	canonicalSearchQuery trawlkit.Query,
	maximumReturnedSearchMatchCount int,
) *federationcontract.FederatedTrawlerSearchOperation {
	response := r.runUnifiedAndFederatedSearch(
		ctx,
		trawlers,
		canonicalSearchQuery,
		maximumReturnedSearchMatchCount,
		"",
		nil,
	)
	r.logTrawlerFailures(response.GetOperationFailures())
	for _, match := range response.GetSearchMatchesInDisplayOrder() {
		render.PrepareSearchMatchMonetaryAmountForApp(match.GetSearchMatchPresentation())
		if presentation := match.GetSearchMatchPresentation(); presentation != nil && presentation.GetAppleLibraryPhotoFacts() != nil {
			presentation.PhysicalPlaceNamesSpecificToBroadest = render.SearchMatchPhysicalPlaceNamesForHumanOutput(presentation)
		}
	}
	return response
}

func (r *Runtime) appOpenResponse(
	ctx context.Context,
	selectedTrawler *trawlkit.RegisteredTrawlerIdentity,
	localShortReference *trawlkit.LocalTrawlerShortReference,
	recordAnchor *trawlkit.RecordAnchorIdentifier,
	requestedTrawlLink *trawlkit.GloballyRoutableTrawlLink,
) *open.OpenResponse {
	response := federation.Open(
		ctx,
		r.federationOpenTrawlers(discoverInstalledTrawlers(ctx)),
		selectedTrawler,
		localShortReference,
		recordAnchor,
	)
	response.RequestedTrawlLink = requestedTrawlLink
	r.logOpenFailure(response)
	if record := response.GetRecord(); record != nil && record.GetOpenedPhotoRecord() != nil {
		record.TypedOpenedRecord = &open.OpenRecord_TrawlerSpecificOpenedRecordPresentation{
			TrawlerSpecificOpenedRecordPresentation: render.PhotoOpenedRecordPresentation(record.GetOpenedPhotoRecord()),
		}
	}
	if record := response.GetRecord(); record != nil && record.GetOpenedEmailMessageRecord() != nil {
		record.TypedOpenedRecord = &open.OpenRecord_TrawlerSpecificOpenedRecordPresentation{
			TrawlerSpecificOpenedRecordPresentation: render.EmailOpenedRecordPresentation(record.GetOpenedEmailMessageRecord()),
		}
	}
	return response
}

func appUpdateAlreadyRunningResponse() *federationcontract.FederatedTrawlerArchiveUpdateOperation {
	return &federationcontract.FederatedTrawlerArchiveUpdateOperation{
		Outcome: federationcontract.OperationOutcome_OPERATION_OUTCOME_FAILED,
		OperationFailures: []*federationcontract.TrawlerOperationFailure{{
			FailureCode:    federationcontract.FailureCode_FAILURE_CODE_ALREADY_UPDATING,
			FailureMessage: "OpenTrawl is already updating.",
		}},
	}
}
