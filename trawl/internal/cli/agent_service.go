package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	federationcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/trawlkit/semantic"
)

// agentArchiveService answers read-only agent and remote app requests for
// trawl mcp, coalesces background archive updates after authenticated device
// ingest batches are staged, and runs incremental semantic indexing in a
// separate background pass so embedding work never delays archive imports.
type agentArchiveService struct {
	stateRoot                   string
	builtIns                    registeredTrawlerManifestSnapshot
	reservedPluginNames         map[string]struct{}
	coalescedUpdateMutex        sync.Mutex
	coalescedUpdateCtx          context.Context
	coalescedUpdateCancel       context.CancelFunc
	coalescedUpdateStopped      bool
	pendingIngestUpdateTrawlers map[string]struct{}
	ingestUpdateTimer           *time.Timer
	ingestUpdateRunning         bool
	pendingSemanticSyncTrawlers map[string]struct{}
	semanticSyncTimer           *time.Timer
	semanticSyncRunning         bool
}

func newAgentArchiveService(stateRoot string) *agentArchiveService {
	updateCtx, updateCancel := context.WithCancel(context.Background())
	builtIns := builtInTrawlerSnapshot()
	return &agentArchiveService{
		builtIns:                    builtIns,
		reservedPluginNames:         builtIns.reservedPluginIdentifiers(),
		stateRoot:                   stateRoot,
		coalescedUpdateCtx:          updateCtx,
		coalescedUpdateCancel:       updateCancel,
		pendingIngestUpdateTrawlers: map[string]struct{}{},
		pendingSemanticSyncTrawlers: map[string]struct{}{},
	}
}

const (
	remoteIngestUpdateCoalesceDelay            = 1 * time.Second
	remoteIngestUpdateLockInitialRetryDelay    = 250 * time.Millisecond
	remoteIngestUpdateLockMaximumRetryDelay    = 2 * time.Second
	remoteIngestUpdateLockMaximumWaitDuration  = 15 * time.Minute
	remoteIngestUpdateFailureInitialRetryDelay = 2 * time.Second
	remoteIngestUpdateFailureMaximumRetryDelay = 15 * time.Second
	remoteIngestUpdateFailureMaxRetryCount     = 60
	remoteIngestSemanticSyncCoalesceDelay      = 500 * time.Millisecond
)

// stopBackgroundUpdates cancels any pending debounced ingest or semantic timers
// and any in-flight background work on server shutdown.
func (service *agentArchiveService) stopBackgroundUpdates() {
	service.coalescedUpdateMutex.Lock()
	service.coalescedUpdateStopped = true
	cancel := service.coalescedUpdateCancel
	if service.ingestUpdateTimer != nil {
		service.ingestUpdateTimer.Stop()
		service.ingestUpdateTimer = nil
	}
	clear(service.pendingIngestUpdateTrawlers)
	if service.semanticSyncTimer != nil {
		service.semanticSyncTimer.Stop()
		service.semanticSyncTimer = nil
	}
	clear(service.pendingSemanticSyncTrawlers)
	service.coalescedUpdateMutex.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (service *agentArchiveService) resumeMobileLogs() {
	scheduledForUpdate := make(map[string]struct{}, len(supportedRemoteIngestSourceIdentities))
	for _, source := range supportedRemoteIngestSourceIdentities {
		pending, err := trawlkit.MobileLogNeedsReplay(service.coalescedUpdateCtx, service.stateRoot, trawlkit.NewRegisteredTrawlerIdentity(source))
		if pending || err != nil {
			scheduledForUpdate[source] = struct{}{}
			service.scheduleCoalescedTrawlerUpdate(source)
		}
	}
	var semanticCandidates []string
	for _, source := range supportedRemoteIngestSourceIdentities {
		if _, updating := scheduledForUpdate[source]; !updating {
			semanticCandidates = append(semanticCandidates, source)
		}
	}
	if len(semanticCandidates) == 0 {
		return
	}
	resolvedStateRoot, err := trawlkit.ResolveStateRoot(service.stateRoot)
	if err != nil {
		return
	}
	lagging, err := semantic.TrawlersNeedingSemanticSync(service.coalescedUpdateCtx, resolvedStateRoot, semanticCandidates)
	if err == nil && len(lagging) > 0 {
		service.scheduleCoalescedSemanticSync(lagging)
	}
}

// scheduleCoalescedTrawlerUpdate debounces background archive updates after a
// device stages one or more immutable ingest batches. All pending mobile
// sources share one coordinated runner so concurrent Health and Location
// uploads update together in one lock acquisition instead of colliding.
func (service *agentArchiveService) scheduleCoalescedTrawlerUpdate(trawlerIdentity string) {
	trawlerIdentity = strings.ToLower(strings.TrimSpace(trawlerIdentity))
	if trawlerIdentity == "" {
		return
	}
	service.coalescedUpdateMutex.Lock()
	defer service.coalescedUpdateMutex.Unlock()
	if service.coalescedUpdateStopped {
		return
	}
	if service.coalescedUpdateCtx == nil {
		service.coalescedUpdateCtx, service.coalescedUpdateCancel = context.WithCancel(context.Background())
	}
	if service.pendingIngestUpdateTrawlers == nil {
		service.pendingIngestUpdateTrawlers = map[string]struct{}{}
	}
	service.pendingIngestUpdateTrawlers[trawlerIdentity] = struct{}{}
	if service.ingestUpdateRunning {
		return
	}
	// Do not defer import indefinitely while history is streaming.
	if service.ingestUpdateTimer != nil {
		return
	}
	service.ingestUpdateTimer = time.AfterFunc(remoteIngestUpdateCoalesceDelay, func() {
		service.runCoalescedIngestUpdates()
	})
}

func (service *agentArchiveService) drainPendingIngestTrawlersLocked() []string {
	if len(service.pendingIngestUpdateTrawlers) == 0 {
		return nil
	}
	trawlers := make([]string, 0, len(service.pendingIngestUpdateTrawlers))
	for id := range service.pendingIngestUpdateTrawlers {
		trawlers = append(trawlers, id)
	}
	clear(service.pendingIngestUpdateTrawlers)
	sort.Strings(trawlers)
	return trawlers
}

func (service *agentArchiveService) runCoalescedIngestUpdates() {
	service.coalescedUpdateMutex.Lock()
	service.ingestUpdateTimer = nil
	if service.coalescedUpdateStopped || service.ingestUpdateRunning {
		service.coalescedUpdateMutex.Unlock()
		return
	}
	parentCtx := service.coalescedUpdateCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	service.ingestUpdateRunning = true
	service.coalescedUpdateMutex.Unlock()

	for {
		service.coalescedUpdateMutex.Lock()
		if service.coalescedUpdateStopped {
			service.ingestUpdateRunning = false
			service.coalescedUpdateMutex.Unlock()
			return
		}
		trawlerIdentities := service.drainPendingIngestTrawlersLocked()
		if len(trawlerIdentities) == 0 {
			service.ingestUpdateRunning = false
			service.coalescedUpdateMutex.Unlock()
			return
		}
		service.coalescedUpdateMutex.Unlock()

		service.runIngestUpdateBatchWithRetries(parentCtx, trawlerIdentities)
	}
}

func (service *agentArchiveService) runIngestUpdateBatchWithRetries(
	parentCtx context.Context,
	trawlerIdentities []string,
) {
	lockRetryDelay := remoteIngestUpdateLockInitialRetryDelay
	lockWaitStarted := time.Time{}
	failureRetryDelay := remoteIngestUpdateFailureInitialRetryDelay
	failureAttempts := 0

	pendingBatch := append([]string(nil), trawlerIdentities...)
	for len(pendingBatch) > 0 && parentCtx.Err() == nil {
		// Merge any sources that arrived while waiting for a retry. If a brand-new
		// source joined, give it a fresh retry budget so an earlier failing source's
		// cap cannot drop the newly arrived upload.
		var addedNewSource bool
		pendingBatch, addedNewSource = service.mergeNewlyPendingIngestTrawlers(pendingBatch)
		if addedNewSource {
			lockRetryDelay = remoteIngestUpdateLockInitialRetryDelay
			lockWaitStarted = time.Time{}
			failureRetryDelay = remoteIngestUpdateFailureInitialRetryDelay
			failureAttempts = 0
		}

		// Partition by each source's own run.lock rather than waiting on global
		// update.lock, so mobile batches become searchable immediately even while
		// a scheduled __app update is busy updating unrelated desktop sources.
		readyBatch, busyBatch := service.partitionIngestTrawlersByRunLock(pendingBatch)
		if len(readyBatch) == 0 {
			if lockWaitStarted.IsZero() {
				lockWaitStarted = time.Now()
			}
			if time.Since(lockWaitStarted) >= remoteIngestUpdateLockMaximumWaitDuration {
				return
			}
			if !waitForBackgroundRetry(parentCtx, lockRetryDelay) {
				return
			}
			lockRetryDelay = min(lockRetryDelay*2, remoteIngestUpdateLockMaximumRetryDelay)
			continue
		}

		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Minute)
		operation, resolvedTrawlers, toctouBusy, runErr := service.executeIngestUpdateBatch(ctx, readyBatch)
		cancel()

		if parentCtx.Err() != nil {
			return
		}
		if runErr == nil {
			if semanticTrawlers := semanticSyncTrawlersForUpdateOperation(operation, resolvedTrawlers); len(semanticTrawlers) > 0 {
				service.scheduleCoalescedSemanticSync(semanticTrawlers)
			}
			allBusy := mergeUniqueSortedStrings(busyBatch, toctouBusy)
			failedForRetry := service.failedIngestTrawlersNeedingReplay(parentCtx, operation)
			if len(allBusy) == 0 && len(failedForRetry) == 0 {
				return
			}
			if len(allBusy) == 0 {
				lockRetryDelay = remoteIngestUpdateLockInitialRetryDelay
				lockWaitStarted = time.Time{}
			} else if len(resolvedTrawlers) > len(toctouBusy) {
				lockRetryDelay = remoteIngestUpdateLockInitialRetryDelay
			}
			if len(failedForRetry) > 0 {
				if failureAttempts >= remoteIngestUpdateFailureMaxRetryCount {
					failedForRetry = nil
				} else {
					failureAttempts++
				}
			}
			if len(allBusy) > 0 {
				if lockWaitStarted.IsZero() {
					lockWaitStarted = time.Now()
				}
				if time.Since(lockWaitStarted) >= remoteIngestUpdateLockMaximumWaitDuration {
					allBusy = nil
				}
			}
			pendingBatch = mergeUniqueSortedStrings(allBusy, failedForRetry)
			if len(pendingBatch) == 0 {
				return
			}
			retryDelay := failureRetryDelay
			if len(allBusy) > 0 {
				retryDelay = lockRetryDelay
				if len(failedForRetry) > 0 {
					retryDelay = min(lockRetryDelay, failureRetryDelay)
				}
				lockRetryDelay = min(lockRetryDelay*2, remoteIngestUpdateLockMaximumRetryDelay)
			}
			if len(failedForRetry) > 0 {
				failureRetryDelay = min(failureRetryDelay*2, remoteIngestUpdateFailureMaximumRetryDelay)
			}
			if !waitForBackgroundRetry(parentCtx, retryDelay) {
				return
			}
			continue
		}

		replayNeeded := service.filterIngestTrawlersNeedingReplay(parentCtx, readyBatch)
		if len(replayNeeded) > 0 {
			if failureAttempts >= remoteIngestUpdateFailureMaxRetryCount {
				replayNeeded = nil
			} else {
				failureAttempts++
			}
		}
		if len(busyBatch) > 0 {
			if lockWaitStarted.IsZero() {
				lockWaitStarted = time.Now()
			}
			if time.Since(lockWaitStarted) >= remoteIngestUpdateLockMaximumWaitDuration {
				busyBatch = nil
			}
		}
		pendingBatch = mergeUniqueSortedStrings(busyBatch, replayNeeded)
		if len(pendingBatch) == 0 {
			return
		}
		retryDelay := failureRetryDelay
		if len(busyBatch) > 0 {
			retryDelay = lockRetryDelay
			if len(replayNeeded) > 0 {
				retryDelay = min(lockRetryDelay, failureRetryDelay)
			}
			lockRetryDelay = min(lockRetryDelay*2, remoteIngestUpdateLockMaximumRetryDelay)
		}
		if len(replayNeeded) > 0 {
			failureRetryDelay = min(failureRetryDelay*2, remoteIngestUpdateFailureMaximumRetryDelay)
		}
		if !waitForBackgroundRetry(parentCtx, retryDelay) {
			return
		}
	}
}

func (service *agentArchiveService) partitionIngestTrawlersByRunLock(trawlerIdentities []string) (ready []string, busy []string) {
	resolvedStateRoot, err := trawlkit.ResolveStateRoot(service.stateRoot)
	if err != nil {
		return trawlerIdentities, nil
	}
	for _, id := range trawlerIdentities {
		if trawlkit.IsTrawlerRunLockHeld(resolvedStateRoot, trawlkit.NewRegisteredTrawlerIdentity(id)) {
			busy = append(busy, id)
			continue
		}
		ready = append(ready, id)
	}
	return ready, busy
}

func mergeUniqueSortedStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, value := range a {
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	for _, value := range b {
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func (service *agentArchiveService) mergeNewlyPendingIngestTrawlers(current []string) ([]string, bool) {
	service.coalescedUpdateMutex.Lock()
	defer service.coalescedUpdateMutex.Unlock()
	if len(service.pendingIngestUpdateTrawlers) == 0 {
		return current, false
	}
	merged := make(map[string]struct{}, len(current)+len(service.pendingIngestUpdateTrawlers))
	for _, id := range current {
		merged[id] = struct{}{}
	}
	addedNew := false
	for id := range service.pendingIngestUpdateTrawlers {
		if _, existed := merged[id]; !existed {
			addedNew = true
		}
		merged[id] = struct{}{}
	}
	clear(service.pendingIngestUpdateTrawlers)
	out := make([]string, 0, len(merged))
	for id := range merged {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, addedNew
}

func (service *agentArchiveService) executeIngestUpdateBatch(
	ctx context.Context,
	trawlerIdentities []string,
) (*federationcontract.FederatedTrawlerArchiveUpdateOperation, []InstalledTrawler, []string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}

	updateRuntime := &Runtime{
		ctx:       ctx,
		output:    render.NewTrawlCommandOutput(&bytes.Buffer{}, &bytes.Buffer{}, "trawl"),
		root:      &CLI{},
		now:       time.Now,
		timeout:   registeredTrawlerCommandTimeout,
		stateRoot: service.stateRoot,
	}
	_ = updateRuntime.startLogRun("ingest-update")

	installed := discoverInstalledTrawlers(ctx)
	trawlers, err := updateRuntime.selectInstalledTrawlers(installed, trawlerIdentities)
	if err != nil {
		return nil, nil, nil, updateRuntime.finishLogRun(err)
	}
	trawlers, err = trawlersForSharedOperation(
		trawlers,
		federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_UPDATE,
		true,
	)
	if err != nil {
		return nil, nil, nil, updateRuntime.finishLogRun(err)
	}
	trawlers = canonicalUpdateTrawlers(trawlers)
	if len(trawlers) == 0 {
		return nil, nil, nil, updateRuntime.finishLogRun(render.NoTrawlersAreAvailable())
	}

	operation, busyTrawlers, err := updateRuntime.runUpdateBatchUnlocked(
		trawlers,
		nil,
		installed,
		nil,
		nil,
		false,
	)
	if err != nil {
		return nil, trawlers, busyTrawlers, updateRuntime.finishLogRun(err)
	}
	updateRuntime.logTrawlerFailures(operation.GetOperationFailures())
	_ = updateRuntime.finishLogRun(outcomeExit(operation.GetOutcome()))
	return operation, trawlers, busyTrawlers, nil
}

func (service *agentArchiveService) failedIngestTrawlersNeedingReplay(
	ctx context.Context,
	operation *federationcontract.FederatedTrawlerArchiveUpdateOperation,
) []string {
	if operation == nil || len(operation.GetOperationFailures()) == 0 {
		return nil
	}
	failed := make([]string, 0, len(operation.GetOperationFailures()))
	for _, failure := range operation.GetOperationFailures() {
		if id := strings.ToLower(strings.TrimSpace(trawlkit.RegisteredTrawlerIdentityText(failure.GetFailedTrawler()))); id != "" {
			failed = append(failed, id)
		}
	}
	return service.filterIngestTrawlersNeedingReplay(ctx, failed)
}

func (service *agentArchiveService) filterIngestTrawlersNeedingReplay(ctx context.Context, trawlerIdentities []string) []string {
	var retry []string
	for _, id := range trawlerIdentities {
		pending, err := trawlkit.MobileLogNeedsReplay(ctx, service.stateRoot, trawlkit.NewRegisteredTrawlerIdentity(id))
		if pending || err != nil {
			retry = append(retry, id)
		}
	}
	sort.Strings(retry)
	return retry
}

func waitForBackgroundRetry(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (service *agentArchiveService) scheduleCoalescedSemanticSync(trawlerIdentities []string) {
	if len(trawlerIdentities) == 0 {
		return
	}
	service.coalescedUpdateMutex.Lock()
	defer service.coalescedUpdateMutex.Unlock()
	if service.coalescedUpdateStopped {
		return
	}
	if service.coalescedUpdateCtx == nil {
		service.coalescedUpdateCtx, service.coalescedUpdateCancel = context.WithCancel(context.Background())
	}
	if service.pendingSemanticSyncTrawlers == nil {
		service.pendingSemanticSyncTrawlers = map[string]struct{}{}
	}
	for _, id := range trawlerIdentities {
		normalized := strings.ToLower(strings.TrimSpace(id))
		if normalized == "" || normalized == "money" {
			continue
		}
		service.pendingSemanticSyncTrawlers[normalized] = struct{}{}
	}
	if len(service.pendingSemanticSyncTrawlers) == 0 || service.semanticSyncRunning || service.semanticSyncTimer != nil {
		return
	}
	service.semanticSyncTimer = time.AfterFunc(remoteIngestSemanticSyncCoalesceDelay, func() {
		service.runCoalescedSemanticSync()
	})
}

func (service *agentArchiveService) runCoalescedSemanticSync() {
	service.coalescedUpdateMutex.Lock()
	service.semanticSyncTimer = nil
	if service.coalescedUpdateStopped || service.semanticSyncRunning {
		service.coalescedUpdateMutex.Unlock()
		return
	}
	parentCtx := service.coalescedUpdateCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	service.semanticSyncRunning = true
	service.coalescedUpdateMutex.Unlock()

	for {
		service.coalescedUpdateMutex.Lock()
		if service.coalescedUpdateStopped || len(service.pendingSemanticSyncTrawlers) == 0 {
			service.semanticSyncRunning = false
			service.coalescedUpdateMutex.Unlock()
			return
		}
		trawlers := make([]string, 0, len(service.pendingSemanticSyncTrawlers))
		for id := range service.pendingSemanticSyncTrawlers {
			trawlers = append(trawlers, id)
		}
		clear(service.pendingSemanticSyncTrawlers)
		service.coalescedUpdateMutex.Unlock()

		sort.Strings(trawlers)
		ctx, cancel := context.WithTimeout(parentCtx, 10*time.Minute)
		resolvedStateRoot, resolveErr := trawlkit.ResolveStateRoot(service.stateRoot)
		if resolveErr == nil {
			if ready, readyErr := semantic.IsSemanticSearchEnabledAndReady(ctx, resolvedStateRoot); readyErr == nil && ready {
				syncRuntime := &Runtime{
					ctx:       ctx,
					output:    render.NewTrawlCommandOutput(&bytes.Buffer{}, &bytes.Buffer{}, "trawl"),
					root:      &CLI{},
					now:       time.Now,
					timeout:   registeredTrawlerCommandTimeout,
					stateRoot: service.stateRoot,
				}
				_ = syncRuntime.startLogRun("ingest-semantic")
				syncErr := syncRuntime.syncSemanticIndexIncrementallyIfEnabled(ctx, trawlers)
				if syncErr == nil {
					syncErr = ctx.Err()
				}
				_ = syncRuntime.finishLogRun(syncErr)
			}
		}
		cancel()
	}
}

// newAgentRequestRuntime builds a scoped Runtime for one MCP or remote archive
// request.
func (service *agentArchiveService) newAgentRequestRuntime(ctx context.Context, scope agentSourceScope) *Runtime {
	// Keep one view of the installed binaries and grants for this request.
	snapshot := scope.registeredTrawlerManifestSnapshotAllowed(service.builtIns)
	snapshot.addInstalledPlugins(service.stateRoot, service.reservedPluginNames, scope.allowsSource)
	requestCtx := withAgentServingContext(ctx, agentServingContext{
		scopedTrawlers:   snapshot,
		agentSourceScope: scope,
	})
	if !scope.allSourcesAllowed {
		allowedSources := make([]string, 0, len(scope.allowedSourceIdentities))
		for sourceIdentity := range scope.allowedSourceIdentities {
			allowedSources = append(allowedSources, sourceIdentity)
		}
		requestCtx = trawlkit.WithAllowedSourceIdentities(requestCtx, allowedSources)
	}
	return &Runtime{
		ctx:       requestCtx,
		output:    render.NewTrawlCommandOutput(&bytes.Buffer{}, &bytes.Buffer{}, "trawl"),
		root:      &CLI{},
		now:       time.Now,
		timeout:   registeredTrawlerCommandTimeout,
		stateRoot: service.stateRoot,
	}
}

var tailscaleIPv4Prefix = netip.MustParsePrefix("100.64.0.0/10")

// detectTailscaleIdentity returns this machine's Tailscale MagicDNS host name
// and its Tailscale CGNAT IPv4 address (100.64.0.0/10), or empty strings when
// Tailscale is not running.
func detectTailscaleIdentity(ctx context.Context) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, tailscaleExecutable := range []string{
		"tailscale",
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
		"/opt/homebrew/bin/tailscale",
		"/usr/local/bin/tailscale",
		"/run/current-system/sw/bin/tailscale",
		"/nix/var/nix/profiles/default/bin/tailscale",
		"/usr/bin/tailscale",
	} {
		encoded, err := exec.CommandContext(ctx, tailscaleExecutable, "status", "--json").Output() // #nosec G204 -- fixed executable names.
		if err != nil {
			continue
		}
		var tailscaleStatus struct {
			Self struct {
				DNSName      string   `json:"DNSName"`
				TailscaleIPs []string `json:"TailscaleIPs"`
			} `json:"Self"`
		}
		if json.Unmarshal(encoded, &tailscaleStatus) != nil {
			continue
		}
		dnsName := strings.TrimSuffix(tailscaleStatus.Self.DNSName, ".")
		var tailscaleIPv4 string
		for _, rawIP := range tailscaleStatus.Self.TailscaleIPs {
			if address, err := netip.ParseAddr(rawIP); err == nil && tailscaleIPv4Prefix.Contains(address) {
				tailscaleIPv4 = rawIP
				break
			}
		}
		if dnsName != "" || tailscaleIPv4 != "" {
			return dnsName, tailscaleIPv4
		}
	}
	return "", ""
}
