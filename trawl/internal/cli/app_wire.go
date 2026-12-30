package cli

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	photos "github.com/opentrawl/opentrawl/trawlers/photos"
	"github.com/opentrawl/opentrawl/trawlkit"
	app "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/app"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/proto"
)

const (
	appWireCommand                    = "__app"
	defaultMaximumAppSearchMatchCount = 20
	appFrameLimit                     = 16 << 20
	appFetchPhotoTimeout              = 90 * time.Second
)

func isAppWireCommand(args []string) bool {
	return len(args) > 0 && args[0] == appWireCommand
}

func executeAppWire(
	args []string,
	output render.TrawlCommandOutput,
	machineReadableProtocolOutputStream io.Writer,
	timeout time.Duration,
	stateRoot string,
) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: trawl %s status|update|search|open|fetch-photo", appWireCommand)
	}
	runtime := &Runtime{
		ctx: context.Background(), output: output, machineReadableProtocolOutputStream: machineReadableProtocolOutputStream,
		root: &CLI{}, now: time.Now, timeout: timeout, stateRoot: stateRoot,
	}
	if args[1] == "status" {
		// The app asks for status all the time, so it leaves no log lines.
		return runtime.runAppStatus()
	}
	_ = runtime.startLogRun("app-" + args[1])
	return runtime.finishLogRun(runtime.runAppOperation(args))
}

func (r *Runtime) runAppOperation(args []string) error {
	switch args[1] {
	case "update":
		if outputFile, ok := r.machineReadableProtocolOutputStream.(*os.File); ok && outputFile.Fd() == uintptr(syscall.Stdout) {
			return r.runAppUpdateUntilParentExits(args[2:])
		}
		return r.runAppUpdate(args[2:])
	case "search":
		return r.runAppSearch(args[2:])
	case "open":
		return r.runAppOpen(args[2:])
	case "fetch-photo":
		return r.runAppFetchPhoto(args[2:])
	default:
		return fmt.Errorf("usage: trawl %s status|update|search|open|fetch-photo", appWireCommand)
	}
}

func (r *Runtime) runAppUpdateUntilParentExits(args []string) error {
	// The app gives the updater /dev/null on stdin. Watch reparenting
	// even when the updater is waiting for a worker and emits no frames.
	appParentPID := os.Getppid()
	if appParentPID == 1 {
		return nil
	}
	// A progress frame can race with app exit. Handle SIGPIPE while
	// the updater cancels and waits for its workers to exit.
	signalContext, stopSignals := signal.NotifyContext(r.ctx, syscall.SIGTERM, syscall.SIGPIPE)
	defer stopSignals()
	updateContext, cancelUpdate := context.WithCancel(signalContext)
	defer cancelUpdate()
	r.ctx = updateContext
	go cancelContextWhenParentProcessExits(updateContext, appParentPID, cancelUpdate)

	err := r.runAppUpdate(args)
	if updateContext.Err() != nil || errors.Is(err, syscall.EPIPE) {
		return nil
	}
	return err
}

func cancelContextWhenParentProcessExits(parentWatchContext context.Context, expectedParentProcessID int, cancelChild context.CancelFunc) {
	parentCheck := time.NewTicker(100 * time.Millisecond)
	defer parentCheck.Stop()
	for os.Getppid() == expectedParentProcessID {
		select {
		case <-parentWatchContext.Done():
			return
		case <-parentCheck.C:
		}
	}
	cancelChild()
}

func (r *Runtime) runAppStatus() error {
	registeredTrawlerManifestSnapshot := installedTrawlerSnapshot(r.stateRoot)
	return writeAppResponse(r.machineReadableProtocolOutputStream, r.appStatusResponse(r.ctx, registeredTrawlerManifestSnapshot))
}

func (r *Runtime) runAppUpdate(args []string) error {
	flags := flag.NewFlagSet(appWireCommand+" update", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var trawlerIdentities repeatedStringFlag
	flags.Var(&trawlerIdentities, "trawler", "trawler manifest identity")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return fmt.Errorf("usage: trawl %s update [--trawler ID]", appWireCommand)
	}
	// A menu-bar app can retain the previous list between hourly refreshes.
	// Intersect that selection with the current catalogue. Never interpret an
	// empty intersection as a request to update all the installed sources.
	allInstalledTrawlers := discoverInstalledTrawlers(r.ctx)
	events := appUpdateEventWriter{writer: r.machineReadableProtocolOutputStream}
	trawlers := allInstalledTrawlers
	if len(trawlerIdentities) > 0 {
		requested := make(map[string]bool, len(trawlerIdentities))
		for _, id := range trawlerIdentities {
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("trawler manifest identity is required")
			}
			requested[strings.TrimSpace(id)] = true
		}
		trawlers = make([]InstalledTrawler, 0, len(requested))
		for _, candidate := range allInstalledTrawlers {
			if requested[installedTrawlerIdentityText(candidate)] {
				trawlers = append(trawlers, candidate)
			}
		}
		if len(trawlers) == 0 {
			return events.result(&federation.FederatedTrawlerArchiveUpdateOperation{Outcome: federation.OperationOutcome_OPERATION_OUTCOME_COMPLETE})
		}
	}
	operation, err := r.runUpdateBatch(
		trawlers,
		nil,
		allInstalledTrawlers,
		nil,
		func(trawler InstalledTrawler, phase updatePhase) {
			events.progress(trawler.RegisteredTrawlerManifest.GetRegisteredTrawler(), appArchiveBuildPhase(phase))
		},
	)
	if err != nil {
		var already updateAlreadyRunningError
		if errors.As(err, &already) {
			return events.result(appUpdateAlreadyRunningResponse())
		}
		return err
	}
	if err := events.result(operation); err != nil {
		return err
	}
	if semanticTrawlers := semanticSyncTrawlersForUpdateOperation(operation, trawlers); len(semanticTrawlers) > 0 {
		_ = r.syncSemanticIndexIncrementallyIfEnabled(r.ctx, semanticTrawlers)
	}
	return nil
}

type appUpdateEventWriter struct {
	mu     sync.Mutex
	writer io.Writer
	err    error
}

func (w *appUpdateEventWriter) progress(
	updatingTrawler *trawlkit.RegisteredTrawlerIdentity,
	phase app.ArchiveBuildPhase,
) {
	w.write(&app.TrawlerArchiveUpdateEvent{
		Kind: &app.TrawlerArchiveUpdateEvent_Progress{
			Progress: &app.TrawlerArchiveUpdateProgress{
				UpdatingTrawler: updatingTrawler,
				Phase:           phase,
			},
		},
	})
}

func (w *appUpdateEventWriter) result(response *federation.FederatedTrawlerArchiveUpdateOperation) error {
	w.write(&app.TrawlerArchiveUpdateEvent{
		Kind: &app.TrawlerArchiveUpdateEvent_Result{Result: response},
	})
	return w.err
}

func (w *appUpdateEventWriter) write(message proto.Message) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = writeAppResponse(w.writer, message)
	}
}

func appArchiveBuildPhase(phase updatePhase) app.ArchiveBuildPhase {
	switch phase {
	case updatePhaseBuilding:
		return app.ArchiveBuildPhase_ARCHIVE_BUILD_PHASE_BUILDING
	case updatePhaseFinalising:
		return app.ArchiveBuildPhase_ARCHIVE_BUILD_PHASE_FINALISING
	default:
		return app.ArchiveBuildPhase_ARCHIVE_BUILD_PHASE_UNSPECIFIED
	}
}

type repeatedStringFlag []string

func (values *repeatedStringFlag) String() string { return strings.Join(*values, ",") }

func (values *repeatedStringFlag) Set(value string) error {
	*values = append(*values, value)
	return nil
}

func (r *Runtime) runAppSearch(args []string) error {
	flags := flag.NewFlagSet(appWireCommand+" search", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	trawlerIdentity := flags.String("trawler", "", "trawler manifest identity")
	limit := flags.Int("limit", defaultMaximumAppSearchMatchCount, "maximum number of results")
	after := flags.String("after", "", "results on or after this date")
	before := flags.String("before", "", "results on or before this date or time")
	if err := flags.Parse(args); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(flags.Args(), " "))
	normalizedLimit, err := normalizeSearchLimit(*limit)
	if err != nil {
		return err
	}
	canonicalSearchQuery, err := trawlkitSearchQuery(query, searchOptions{
		limit:  normalizedLimit,
		after:  *after,
		before: *before,
	}, "")
	if err != nil {
		return err
	}
	if canonicalSearchQuery.Text == "" && canonicalSearchQuery.After.IsZero() && canonicalSearchQuery.Before.IsZero() {
		return fmt.Errorf("usage: trawl %s search [--trawler ID] [--after TIME] [--before TIME] [--limit COUNT] [QUERY]", appWireCommand)
	}
	trawlers := discoverInstalledTrawlers(r.ctx)
	if id := strings.TrimSpace(*trawlerIdentity); id != "" {
		selected, ok := findInstalledTrawler(trawlers, id)
		if !ok {
			return fmt.Errorf("trawler %q was not found", id)
		}
		trawlers = []InstalledTrawler{selected}
	}
	trawlers, err = trawlersForSharedOperation(trawlers, federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_SEARCH, strings.TrimSpace(*trawlerIdentity) != "")
	if err != nil {
		return err
	}
	canonicalSearchQuery.SearchTotalIsLowerBoundWhenResultLimitIsReached = true
	return writeAppResponse(
		r.machineReadableProtocolOutputStream,
		r.appSearchResponse(r.ctx, trawlers, canonicalSearchQuery, normalizedLimit),
	)
}

func (r *Runtime) runAppOpen(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: trawl %s open LINK ANCHOR_ID", appWireCommand)
	}
	requestedTrawlLink := trawlkit.NewGloballyRoutableTrawlLink(args[0])
	route, err := trawlkit.ParseGloballyRoutableTrawlLink(requestedTrawlLink)
	if err != nil {
		return fmt.Errorf("open link is not valid")
	}
	if selectedTrawler, found := findInstalledTrawler(discoverInstalledTrawlers(r.ctx), trawlkit.RegisteredTrawlerIdentityText(route.RegisteredTrawler)); found {
		if _, err := trawlersForSharedOperation([]InstalledTrawler{selectedTrawler}, federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN, true); err != nil {
			return err
		}
	}
	response := r.appOpenResponse(
		r.ctx,
		route.RegisteredTrawler,
		route.LocalShortReference,
		trawlkit.NewRecordAnchorIdentifier(args[1]),
		requestedTrawlLink,
	)
	response.RequestedTrawlLink = requestedTrawlLink
	return writeAppResponse(r.machineReadableProtocolOutputStream, response)
}

func (r *Runtime) runAppFetchPhoto(args []string) error {
	if len(args) != 1 || !applePhotoUUIDAcceptedByOpenCommandPattern.MatchString(args[0]) {
		return fmt.Errorf("usage: trawl %s fetch-photo APPLE_PHOTO_UUID", appWireCommand)
	}
	fetchCtx, cancel := context.WithTimeout(r.ctx, appFetchPhotoTimeout)
	defer cancel()
	response := photos.New().FetchPhotoIntoLocalPictureCacheForOpenTrawlApp(
		fetchCtx,
		r.stateRoot,
		strings.ToUpper(strings.TrimSpace(args[0])),
	)
	return writeAppResponse(r.machineReadableProtocolOutputStream, response)
}

func writeAppResponse(w io.Writer, message proto.Message) error {
	size := proto.Size(message)
	if size == 0 || size > appFrameLimit {
		return fmt.Errorf("app protobuf frame is %d bytes; maximum is %d", size, appFrameLimit)
	}
	payload, err := proto.Marshal(message)
	if err != nil {
		return err
	}
	if len(payload) != size {
		return fmt.Errorf("app protobuf frame size changed from %d to %d bytes", size, len(payload))
	}
	var header [4]byte
	binary.LittleEndian.PutUint32(header[:], uint32(len(payload)))
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}
