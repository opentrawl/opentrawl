package cli

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawl/internal/federation"
	"github.com/opentrawl/opentrawl/trawlkit"
	federationcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	updatecontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/trawlkit/semantic"
)

type UpdateCmd struct {
	Args []string `arg:"" optional:"" passthrough:"partial" name:"trawler" help:"Trawler names; one selected trawler can use its own flags"`
}

func (c *UpdateCmd) Run(r *Runtime) error {
	trawlerNames, trawlerArguments, err := splitUpdateArgs(c.Args)
	if err != nil {
		return err
	}
	trawlers, err := r.selectedTrawlerArguments(trawlerNames)
	if err != nil {
		return err
	}
	trawlers, err = trawlersForSharedOperation(trawlers,
		federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_UPDATE, len(trawlerNames) > 0)
	if err != nil {
		return err
	}
	trawlers = canonicalUpdateTrawlers(trawlers)
	if len(trawlerArguments) > 0 && len(trawlers) != 1 {
		return render.TrawlerUpdateOptionsNeedOneTrawler()
	}
	if len(trawlers) == 0 {
		return render.NoTrawlersAreAvailable()
	}
	if updateHelpRequested(trawlerArguments) {
		return r.writeTrawlerUpdateHelp(trawlers[0])
	}
	trawlerArgumentsWithSelectedTrawlerLocalConversationShortReference, _, err := replaceGloballyRoutableConversationLinkWithLocalShortReferenceForSelectedTrawler(
		trawlerArguments,
		trawlers[0],
	)
	if err != nil {
		return err
	}

	operation, err := r.runUpdateBatch(
		trawlers,
		trawlerArgumentsWithSelectedTrawlerLocalConversationShortReference,
		discoverInstalledTrawlers(r.ctx),
		nil,
		nil,
	)
	if err != nil {
		return err
	}
	if err := userInputErrorFromFederatedTrawlerOperationFailures(operation.GetOperationFailures()); err != nil {
		return err
	}
	r.logTrawlerFailures(operation.GetOperationFailures())
	if err := r.output.WriteArchiveUpdate(operation); err != nil {
		return err
	}
	if semanticTrawlers := semanticSyncTrawlersForUpdateOperation(operation, trawlers); len(semanticTrawlers) > 0 {
		_ = r.syncSemanticIndexIncrementallyIfEnabled(r.ctx, semanticTrawlers)
	}
	return outcomeExit(operation.GetOutcome())
}

func semanticSyncTrawlersForUpdateOperation(
	operation *federationcontract.FederatedTrawlerArchiveUpdateOperation,
	requestedTrawlers []InstalledTrawler,
) []string {
	if operation == nil {
		return nil
	}
	requestedByIdentity := make(map[string]InstalledTrawler, len(requestedTrawlers))
	for _, trawler := range requestedTrawlers {
		if id := installedTrawlerIdentityText(trawler); id != "" {
			requestedByIdentity[id] = trawler
		}
	}
	seen := make(map[string]struct{}, len(requestedTrawlers)+1)
	addIdentity := func(raw string) {
		id := strings.ToLower(strings.TrimSpace(raw))
		if id == "" || id == "money" {
			return
		}
		seen[id] = struct{}{}
	}
	for _, result := range operation.GetTrawlerArchiveUpdateResults() {
		id := trawlkit.RegisteredTrawlerIdentityText(result.GetRegisteredTrawler())
		addIdentity(id)
		if trawler, ok := requestedByIdentity[id]; ok && id != "contacts" && trawlkit.TrawlerSupportsPeopleSnapshot(trawler.Trawler) {
			addIdentity("contacts")
		}
	}
	for _, failure := range operation.GetOperationFailures() {
		id := trawlkit.RegisteredTrawlerIdentityText(failure.GetFailedTrawler())
		if _, wasRequested := requestedByIdentity[id]; wasRequested {
			// A failed update may still have committed partial records to index.db.
			addIdentity(id)
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func (r *Runtime) syncSemanticIndexIncrementallyIfEnabled(ctx context.Context, trawlerIdentities []string) error {
	if len(trawlerIdentities) == 0 {
		return nil
	}
	stateRoot, err := trawlkit.ResolveStateRoot(r.stateRoot)
	if err != nil {
		return err
	}
	ready, err := semantic.IsSemanticSearchEnabledAndReady(ctx, stateRoot)
	if err != nil {
		r.logError("semantic_incremental_sync_failed", err)
		return err
	}
	if !ready {
		return nil
	}
	report, buildErr := semantic.BuildOrUpdateSemanticIndex(ctx, stateRoot, semantic.SemanticBuildOptions{
		Trawlers: trawlerIdentities,
	})
	if buildErr != nil {
		r.logError("semantic_incremental_sync_failed", buildErr)
		return buildErr
	}
	r.logInfo("semantic_incremental_sync_done", strings.Join([]string{
		"trawlers=" + logQuote(strings.Join(trawlerIdentities, ",")),
		"embedded=" + strconv.FormatInt(report.ChunksNewlyEmbedded, 10),
		"removed=" + strconv.FormatInt(report.ChunksRemoved, 10),
		"elapsed_ms=" + strconv.FormatInt(report.Elapsed.Milliseconds(), 10),
	}, " "))
	return nil
}

const (
	batchUpdateArchiveBusyInitialRetryDelay = 100 * time.Millisecond
	batchUpdateArchiveBusyMaximumRetryDelay = 500 * time.Millisecond
	batchUpdateArchiveBusyMaximumWait       = 30 * time.Second
)

func (r *Runtime) updateTrawler(
	ctx context.Context,
	trawler InstalledTrawler,
	trawlerArguments []string,
	waitOnBusyArchive bool,
) (*federationcontract.TrawlerArchiveUpdateResult, *federationcontract.TrawlerOperationFailure, bool) {
	started := r.logTrawlerStart(trawler, "update")
	if trawler.TrawlerDiscoveryError != nil {
		r.logTrawlerDone(trawler, "update", started, trawler.TrawlerDiscoveryError)
		return nil, federation.FailureForError(trawler.RegisteredTrawlerManifest, trawler.TrawlerDiscoveryError), false
	}
	report, err := r.runTrawlerUpdateWithBusyWait(ctx, trawler, trawlerArguments, waitOnBusyArchive)
	if err != nil {
		if !waitOnBusyArchive && trawlkit.IsArchiveBusyError(err) {
			r.logInfo("trawler_busy", trawlerField(trawler)+" command=update")
			return nil, nil, true
		}
		r.logTrawlerDone(trawler, "update", started, err)
		failure := federation.FailureForError(trawler.RegisteredTrawlerManifest, err)
		if report.GetHasPendingArchivePages() {
			failure.CommittedPages = report
		}
		if !trawlkit.IsArchiveBusyError(err) {
			r.indexRecordsArchivedByFailedUpdate(ctx, trawler)
		}
		return nil, failure, false
	}
	r.logTrawlerDone(trawler, "update", started, nil)
	return &federationcontract.TrawlerArchiveUpdateResult{
		RegisteredTrawler:            trawler.RegisteredTrawlerManifest.GetRegisteredTrawler(),
		RegisteredTrawlerDisplayName: trawlerHumanName(trawler),
		TrawlerArchiveUpdateReport:   report,
	}, nil, false
}

func (r *Runtime) runTrawlerUpdateWithBusyWait(
	ctx context.Context,
	trawler InstalledTrawler,
	trawlerArguments []string,
	waitOnBusyArchive bool,
) (*updatecontract.TrawlerArchiveUpdateReport, error) {
	delay := batchUpdateArchiveBusyInitialRetryDelay
	waitStarted := time.Time{}
	for {
		report, err := r.runTrawlerUpdateContext(ctx, trawler, trawlerArguments)
		if !waitOnBusyArchive || !trawlkit.IsArchiveBusyError(err) {
			return report, err
		}
		if waitStarted.IsZero() {
			waitStarted = time.Now()
		}
		if time.Since(waitStarted) >= batchUpdateArchiveBusyMaximumWait {
			return report, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return report, ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, batchUpdateArchiveBusyMaximumRetryDelay)
	}
}

// indexRecordsArchivedByFailedUpdate makes what an update that failed part of
// the way still archived findable. A successful update does this itself.
func (r *Runtime) indexRecordsArchivedByFailedUpdate(ctx context.Context, trawler InstalledTrawler) {
	stateRoot, err := trawlkit.ResolveStateRoot(r.stateRoot)
	if err == nil {
		_, err = trawlkit.SyncTrawlerArchiveIndex(ctx, stateRoot, trawler.Trawler, false)
	}
	if err != nil {
		r.logInfo("index_after_failed_update_failed", trawlerField(trawler)+" error="+logQuote(err.Error()))
	}
}

func (r *Runtime) runTrawlerUpdateContext(
	ctx context.Context,
	trawler InstalledTrawler,
	trawlerArguments []string,
) (*updatecontract.TrawlerArchiveUpdateReport, error) {
	executor := r.trawlerExecutor()
	report, err := executor.Update(ctx, trawler.Trawler, trawlerArguments)
	for err == nil && report.GetHasPendingArchivePages() {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		next, runErr := executor.Update(ctx, trawler.Trawler, trawlerArguments)
		if runErr != nil {
			return report, runErr
		}
		added := report.GetArchiveRecordCountAddedByThisUpdate() + next.GetArchiveRecordCountAddedByThisUpdate()
		changed := report.GetArchiveRecordCountUpdatedByThisUpdate() + next.GetArchiveRecordCountUpdatedByThisUpdate()
		removed := report.GetArchiveRecordCountRemovedByThisUpdate() + next.GetArchiveRecordCountRemovedByThisUpdate()
		report = &updatecontract.TrawlerArchiveUpdateReport{
			ArchiveRecordCountAddedByThisUpdate: &added, ArchiveRecordCountUpdatedByThisUpdate: &changed,
			ArchiveRecordCountRemovedByThisUpdate: &removed, HasPendingArchivePages: next.GetHasPendingArchivePages(),
		}
	}
	return report, err
}

func updateHelpRequested(arguments []string) bool {
	for _, argument := range arguments {
		if argument == "-h" || argument == "--help" {
			return true
		}
	}
	return false
}

func (r *Runtime) writeTrawlerUpdateHelp(trawler InstalledTrawler) error {
	updateHelp := render.CommandHelp{
		CommandWordsAfterTrawlInvocation: []string{"update", trawlerCommandToken(trawler)},
		CommandDescription:               "Update the " + trawlerHumanName(trawler) + " archive",
	}
	for _, command := range trawler.RegisteredTrawlerManifest.GetRegisteredTrawlerCommandDeclarations() {
		if command != nil &&
			command.GetSharedTrawlerOperation() == federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_UPDATE {
			updateHelp.CommandFlagsInDisplayOrder = trawlerCommandFlagHelp(command)
		}
	}
	return r.output.WriteCommandHelp(updateHelp)
}

func splitUpdateArgs(arguments []string) ([]string, []string, error) {
	firstFlag := len(arguments)
	for index, argument := range arguments {
		if argument == "--" || strings.HasPrefix(argument, "-") {
			firstFlag = index
			break
		}
	}
	trawlerNames := append([]string(nil), arguments[:firstFlag]...)
	trawlerArguments := append([]string(nil), arguments[firstFlag:]...)
	if len(trawlerArguments) > 0 && trawlerArguments[0] == "--" {
		trawlerArguments = trawlerArguments[1:]
	}
	return trawlerNames, trawlerArguments, nil
}
