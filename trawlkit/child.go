package trawlkit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	cklog "github.com/opentrawl/opentrawl/trawlkit/log"
	"github.com/opentrawl/opentrawl/trawlkit/output"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	updatecontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	worker "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/worker"
	"github.com/opentrawl/opentrawl/trawlkit/prototransport"
)

type childFrame struct {
	kind                    childFrameKind
	progress                Progress
	logText                 string
	archiveIndexChangeBatch *indexcontract.ArchiveIndexChangeBatch
	trawlerCommandResponse  *command.TrawlerCommandResponse
	updateReport            *updatecontract.TrawlerArchiveUpdateReport
	errorDescription        *output.ErrorDescription
}

type childFrameKind int

const (
	childFrameResult childFrameKind = iota
	childFrameProgress
	childFrameLog
	childFrameArchiveIndexChangeBatch
)

const (
	childStateRootEnv        = "TRAWLKIT_STATE_ROOT"
	childRunIDEnv            = "TRAWLKIT_RUN_ID"
	childParentFDEnv         = "TRAWLKIT_PARENT_FD"
	childIndexSinceCursorEnv = "TRAWLKIT_INDEX_SINCE_CURSOR"
)

type childLogFrameWriter struct {
	mu      sync.Mutex
	w       io.Writer
	pending string
}

func (w *childLogFrameWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	text := w.pending + string(p)
	w.pending = ""
	for {
		line, rest, ok := strings.Cut(text, "\n")
		if !ok {
			w.pending = text
			return len(p), nil
		}
		text = rest
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if err := writeChildFrame(w.w, childLogFrame(line)); err != nil {
			return len(p), err
		}
	}
}

type childRunError struct {
	description output.ErrorDescription
	code        int
}

func (e childRunError) Error() string {
	return e.description.Message
}

func (e childRunError) ExitCode() int {
	if e.code == 0 {
		return 1
	}
	return e.code
}

func (e childRunError) ErrorDescription() output.ErrorDescription {
	return e.description
}

func (e childRunError) Is(target error) bool {
	return target == context.Canceled && strings.EqualFold(strings.TrimSpace(e.description.Code), "cancelled")
}

type childWireEnvError struct {
	name    string
	invalid bool
}

func (e childWireEnvError) Error() string {
	if e.invalid {
		return fmt.Sprintf("%s is invalid", e.name)
	}
	return fmt.Sprintf("%s is required", e.name)
}

func (e childWireEnvError) ExitCode() int {
	return 2
}

func (e childWireEnvError) ErrorDescription() output.ErrorDescription {
	return output.ErrorDescription{
		Code:    "usage",
		Message: e.Error(),
	}
}

func (r runner) runWireChild(ctx context.Context, argv []string, trawlers []Trawler) int {
	stopParentWatch, err := watchParentLifetime()
	if err != nil {
		description := TrawlerOperationErrorDescription(err)
		frame := childResultFrame(nil, nil, &description)
		_ = writeChildFrame(r.opts.stdout, frame)
		return exitCodeFor(err)
	}
	defer stopParentWatch()
	globals, err := parseGlobal(argv)
	var result executionResult
	if err == nil {
		globals, err = childWireGlobals(globals)
	}
	if err == nil {
		trawler, rest, selectErr := selectTrawler(globals.args, trawlers)
		if selectErr != nil {
			err = selectErr
		} else if len(rest) == 1 && rest[0] == internalPeopleReconcileTrawlerCommand {
			command, requestErr := r.peopleReconcileTrawlerCommandFromInput()
			if requestErr != nil {
				err = requestErr
			} else {
				result = r.runInProcess(ctx, trawler, command, globals, true)
				err = result.err
			}
		} else {
			result = r.dispatch(ctx, trawler, rest, globals, true)
			err = result.err
		}
	}
	var description *output.ErrorDescription
	if err != nil {
		errorDescription := TrawlerOperationErrorDescription(err)
		description = &errorDescription
	}
	frame := childResultFrame(result.trawlerCommandResponse, result.updateReport, description)
	if writeErr := writeChildFrame(r.opts.stdout, frame); writeErr != nil && err == nil {
		return 1
	}
	return exitCodeFor(err)
}

func (r runner) runChild(ctx context.Context, trawler Trawler, command targetTrawlerCommand, globals globalOptions) executionResult {
	paths, err := resolveTrawlerArchivePaths(globals.stateRoot, trawler.RegisteredTrawlerDeclaration())
	if err != nil {
		return executionResult{err: err}
	}
	runLog, err := r.openRunLog(paths, command, globals, false)
	if err != nil {
		return executionResult{err: err}
	}
	if command.sharedOperation != federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_METADATA {
		if err := trawler.LoadTrawlerConfiguration(paths.TrawlerConfigurationPath); err != nil {
			_ = finishRunLog(runLog, err)
			return executionResult{err: err}
		}
	}

	executable := r.opts.executable
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			err = fmt.Errorf("resolve executable: %w", err)
			_ = finishRunLog(runLog, err)
			return executionResult{err: err}
		}
	}
	args := append([]string{}, r.opts.childPrefixArgs...)
	args = append(args, HiddenWireSubcommand)
	switch globals.verbosity {
	case 1:
		args = append(args, "-v")
	case 2:
		args = append(args, "-vv")
	}
	args = append(args, RegisteredTrawlerIdentityText(trawler.RegisteredTrawlerDeclaration().RegisteredTrawler))
	args = append(args, command.childArgs()...)
	if command.bespoke != nil {
		args = append(args, command.invocationArguments...)
	} else {
		args = append(args, command.args...)
	}
	cmd := exec.Command(executable, args...) // #nosec G204 -- self-reexec path and test helper are controlled by the runner.
	configureChildCommand(cmd)
	env := r.opts.childEnv
	if len(env) == 0 {
		env = os.Environ()
	} else {
		env = append([]string(nil), env...)
	}
	env = setEnvValue(env, childStateRootEnv, paths.StateRoot)
	env = setEnvValue(env, childRunIDEnv, runLog.RunID())
	trawlerID := RegisteredTrawlerIdentityText(paths.RegisteredTrawler)
	if sinceCursor := readTrawlerIndexCursorFromStateRoot(ctx, paths.StateRoot, trawlerID); sinceCursor != "" {
		env = setEnvValue(env, childIndexSinceCursorEnv, sinceCursor)
	} else {
		env = setEnvValue(env, childIndexSinceCursorEnv, "")
	}
	lifetime, err := newParentLifetimePipe(cmd, env)
	if err != nil {
		_ = finishRunLog(runLog, err)
		return executionResult{err: err}
	}
	defer func() { _ = lifetime.Close() }()
	cmd.Env = lifetime.env
	if r.opts.childRequest != nil {
		var input bytes.Buffer
		if err := prototransport.WriteDelimited(&input, r.opts.childRequest); err != nil {
			_ = finishRunLog(runLog, err)
			return executionResult{err: fmt.Errorf("encode child request: %w", err)}
		}
		cmd.Stdin = &input
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return executionResult{err: fmt.Errorf("open child stdout: %w", err)}
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		err = fmt.Errorf("start child: %w", err)
		_ = finishRunLog(runLog, err)
		return executionResult{err: err}
	}
	lifetime.childStarted()
	watchdog := r.opts.watchdog
	if command.timeout > 0 {
		watchdog = command.timeout
	}
	result, stagedIndexBatches := waitForChild(ctx, cmd, stdout, stderr.String, watchdog, r.opts.killGrace, runLog, globals.verbosity, r.opts.stderr, r.opts.newWatchdogTimer)
	if result.err == nil {
		switch {
		case command.sharedOperation == federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_UPDATE ||
			command.name == internalPeopleReconcileTrawlerCommand:
			if result.updateReport == nil || result.trawlerCommandResponse != nil {
				result = executionResult{err: errors.New("update child returned the wrong terminal result")}
			}
		case result.trawlerCommandResponse == nil || result.updateReport != nil:
			result = executionResult{err: errors.New("child returned a update result for a non-update command")}
		}
	}
	if result.err == nil && len(stagedIndexBatches) > 0 {
		result.err = commitChildIndexChangeBatches(ctx, paths, trawler, trawlerID, stagedIndexBatches)
	}
	if result.err == nil && result.trawlerCommandResponse != nil {
		result.localShortReferencesByCanonicalRecordReference, result.err =
			resolveChildCommandShortReferences(ctx, paths, trawlerID, result.trawlerCommandResponse)
		result.trawlerCommandRenderContext = trawlerCommandRenderContext(
			trawler.RegisteredTrawlerDeclaration(),
			command,
			result.trawlerCommandResponse,
		)
	}
	if err := finishRunLog(runLog, result.err); result.err == nil && err != nil {
		result.err = err
	}
	return result
}

func commitChildIndexChangeBatches(
	ctx context.Context,
	paths resolvedTrawlerArchivePaths,
	trawler Trawler,
	trawlerID string,
	stagedIndexBatches []*indexcontract.ArchiveIndexChangeBatch,
) error {
	coreShortRefStore, err := openCoreShortReferenceStore(ctx, paths, coreShortReferenceStoreReadWrite)
	if err != nil || coreShortRefStore == nil {
		return err
	}
	displayName := strings.TrimSpace(trawler.RegisteredTrawlerDeclaration().RegisteredTrawlerDisplayName)
	if displayName == "" {
		displayName = trawlerID
	}
	pubErr := publishIndexChangeBatchesToCoreStore(
		ctx,
		coreShortRefStore,
		paths.StateRoot,
		trawlerID,
		displayName,
		paths.TrawlerArchivePath,
		stagedIndexBatches,
	)
	closeErr := coreShortRefStore.Close()
	if pubErr != nil {
		return pubErr
	}
	return closeErr
}

func resolveChildCommandShortReferences(
	ctx context.Context,
	paths resolvedTrawlerArchivePaths,
	trawlerID string,
	response *command.TrawlerCommandResponse,
) ([]CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, error) {
	if len(trawlerCommandResponseCanonicalRecordReferences(response)) == 0 {
		return nil, nil
	}
	coreShortRefStore, err := openCoreShortReferenceStore(ctx, paths, coreShortReferenceStoreReadWrite)
	if err != nil {
		return nil, err
	}
	request := &TrawlerCommandExecutionRequest{
		coreShortReferenceStore:       coreShortRefStore,
		TrawlerArchivePaths:           paths.TrawlerArchivePaths,
		registeredTrawlerIdentityText: trawlerID,
		stateRoot:                     paths.StateRoot,
	}
	refs, resolveErr := trawlerCommandResponseLocalShortReferencesByCanonicalRecordReference(ctx, request, response)
	closeErr := coreShortRefStore.Close()
	if resolveErr != nil {
		return refs, resolveErr
	}
	return refs, closeErr
}

func (r runner) peopleReconcileTrawlerCommandFromInput() (targetTrawlerCommand, error) {
	var request worker.Request
	if err := prototransport.ReadDelimited(bufio.NewReader(r.opts.stdin), &request); err != nil {
		return targetTrawlerCommand{}, fmt.Errorf("read People reconciliation request: %w", err)
	}
	reconcile := request.GetReconcilePeople()
	if reconcile == nil {
		return targetTrawlerCommand{}, errors.New("child request is not a People reconciliation")
	}
	peopleSnapshotTrawlerIdentity := RegisteredTrawlerIdentityText(reconcile.GetPeopleSnapshotTrawler())
	if peopleSnapshotTrawlerIdentity == "" {
		return targetTrawlerCommand{}, errors.New("people snapshot trawler identity is required")
	}
	snapshot := reconcile.GetTrawlerPeopleSnapshot()
	if validationError := ValidateTrawlerPeopleSnapshot(snapshot); validationError != nil {
		return targetTrawlerCommand{}, fmt.Errorf("invalid people snapshot: %w", validationError)
	}
	return targetTrawlerCommand{
		name:      internalPeopleReconcileTrawlerCommand,
		mutates:   true,
		storeMode: storeWrite,
		sharedOperationExecution: &executePeopleReconciliationOperation{
			peopleSnapshotTrawler: reconcile.GetPeopleSnapshotTrawler(),
			snapshot:              snapshot,
		},
	}, nil
}

func childWireGlobals(globals globalOptions) (globalOptions, error) {
	stateRoot := strings.TrimSpace(os.Getenv(childStateRootEnv))
	if stateRoot == "" {
		return globals, childWireEnvError{name: childStateRootEnv}
	}
	runID := strings.TrimSpace(os.Getenv(childRunIDEnv))
	if runID == "" {
		return globals, childWireEnvError{name: childRunIDEnv}
	}
	globals.stateRoot = stateRoot
	globals.runID = runID
	return globals, nil
}

func setEnvValue(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
}

func waitForChild(ctx context.Context, cmd *exec.Cmd, stdout io.Reader, stderr func() string, watchdog, grace time.Duration, runLog *cklog.Run, verbosity int, logStream io.Writer, newTimer func(time.Duration) watchdogTimer) (executionResult, []*indexcontract.ArchiveIndexChangeBatch) {
	if newTimer == nil {
		newTimer = newRealWatchdogTimer
	}
	frames := make(chan childFrame)
	decodeErrs := make(chan error, 1)
	done := make(chan error, 1)
	// StdoutPipe requires every read to finish before Wait closes the pipe. Keep
	// both operations in one goroutine so a fast child cannot lose its terminal
	// frame to Wait racing the decoder.
	go func() {
		decodeChildFrames(stdout, frames, decodeErrs)
		done <- cmd.Wait()
	}()

	timer := newTimer(watchdog)
	defer timer.stop()
	var terminal *childFrame
	var stagedIndexBatches []*indexcontract.ArchiveIndexChangeBatch
	for {
		select {
		case <-ctx.Done():
			terminateChildAndDrain(cmd, done, frames, decodeErrs, grace)
			return terminalFailure(terminal, ctx.Err()), nil
		case <-timer.tick():
			terminateChildAndDrain(cmd, done, frames, decodeErrs, grace)
			return terminalFailure(terminal, fmt.Errorf("mutating command made no progress for %s", watchdog)), nil
		case frame, ok := <-frames:
			if !ok {
				frames = nil
				continue
			}
			if terminal != nil {
				terminateChildAndDrain(cmd, done, frames, decodeErrs, grace)
				return terminalFailure(terminal, errors.New("child sent a frame after its terminal result")), nil
			}
			timer.reset(watchdog)
			switch frame.kind {
			case childFrameProgress:
				logProgress(runLog, frame.progress)
			case childFrameLog:
				_ = runLog.ShowAlreadyStoredChildLogLine(frame.logText)
			case childFrameArchiveIndexChangeBatch:
				if frame.archiveIndexChangeBatch != nil {
					stagedIndexBatches = append(stagedIndexBatches, frame.archiveIndexChangeBatch)
				}
			case childFrameResult:
				terminal = &frame
			}
		case err := <-decodeErrs:
			waitErr := waitForChildExit(ctx, cmd, done, watchdog, grace, newTimer)
			if !errors.Is(err, io.EOF) {
				if errors.Is(ctx.Err(), context.Canceled) {
					return terminalFailure(terminal, ctx.Err()), nil
				}
				if waitErr != nil {
					return executionResult{err: childExitError(waitErr, stderr())}, nil
				}
				return executionResult{err: fmt.Errorf("read child wire: %w", err)}, nil
			}
			if terminal == nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					return terminalFailure(terminal, ctx.Err()), nil
				}
				if waitErr != nil {
					return executionResult{err: childExitError(waitErr, stderr())}, nil
				}
				return executionResult{err: errors.New("child exited without a result frame")}, nil
			}
			if (terminal.errorDescription != nil || waitErr != nil) && errors.Is(ctx.Err(), context.Canceled) {
				return terminalFailure(terminal, ctx.Err()), nil
			}
			return terminalResult(*terminal, waitErr, stderr()), stagedIndexBatches
		}
	}
}

func terminalFailure(frame *childFrame, err error) executionResult {
	if frame == nil {
		return executionResult{err: err}
	}
	return executionResult{err: err}
}

func terminalResult(frame childFrame, waitErr error, stderr string) executionResult {
	if frame.errorDescription != nil {
		if frame.trawlerCommandResponse != nil || frame.updateReport != nil {
			return executionResult{err: errors.New("child result combined an error with a success result")}
		}
		var exitErr *exec.ExitError
		if waitErr != nil && !errors.As(waitErr, &exitErr) {
			return executionResult{err: childExitError(waitErr, stderr)}
		}
		return executionResult{err: childRunError{description: *frame.errorDescription, code: childProcessExitCode(waitErr)}}
	}
	if waitErr != nil {
		return executionResult{err: childExitError(waitErr, stderr)}
	}
	return executionResult{
		updateReport:           frame.updateReport,
		trawlerCommandResponse: frame.trawlerCommandResponse,
	}
}

func childProgressFrame(progress Progress) childFrame {
	return childFrame{kind: childFrameProgress, progress: progress}
}

func childLogFrame(text string) childFrame {
	return childFrame{kind: childFrameLog, logText: text}
}

func childArchiveIndexChangeBatchFrame(batch *indexcontract.ArchiveIndexChangeBatch) childFrame {
	return childFrame{
		kind:                    childFrameArchiveIndexChangeBatch,
		archiveIndexChangeBatch: batch,
	}
}

func childResultFrame(response *command.TrawlerCommandResponse, report *updatecontract.TrawlerArchiveUpdateReport, errorDescription *output.ErrorDescription) childFrame {
	return childFrame{
		kind:                   childFrameResult,
		trawlerCommandResponse: response,
		updateReport:           report,
		errorDescription:       errorDescription,
	}
}

func childProcessExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 1
}

func waitForChildExit(ctx context.Context, cmd *exec.Cmd, done <-chan error, watchdog, grace time.Duration, newTimer func(time.Duration) watchdogTimer) error {
	if newTimer == nil {
		newTimer = newRealWatchdogTimer
	}
	timer := newTimer(watchdog)
	defer timer.stop()
	select {
	case <-ctx.Done():
		terminateChild(cmd, done, grace)
		return ctx.Err()
	case <-timer.tick():
		terminateChild(cmd, done, grace)
		return fmt.Errorf("mutating command made no progress for %s", watchdog)
	case err := <-done:
		return err
	}
}

// watchdogTimer is the seam the child watchdog uses to measure the no-progress
// window. Production runs on newRealWatchdogTimer, which is a real time.Timer.
// Tests inject a fake so the watchdog never fires on wall-clock scheduling.
type watchdogTimer interface {
	// tick fires when the window elapses with no reset.
	tick() <-chan time.Time
	// reset restarts the window; called on every child frame.
	reset(d time.Duration)
	// stop releases the timer.
	stop()
}

type realWatchdogTimer struct {
	timer *time.Timer
}

func newRealWatchdogTimer(d time.Duration) watchdogTimer {
	return &realWatchdogTimer{timer: time.NewTimer(d)}
}

func (t *realWatchdogTimer) tick() <-chan time.Time { return t.timer.C }

func (t *realWatchdogTimer) reset(d time.Duration) {
	if !t.timer.Stop() {
		select {
		case <-t.timer.C:
		default:
		}
	}
	t.timer.Reset(d)
}

func (t *realWatchdogTimer) stop() { t.timer.Stop() }

func terminateChild(cmd *exec.Cmd, done <-chan error, grace time.Duration) {
	if cmd.Process == nil {
		return
	}
	_ = signalChildProcess(cmd, syscall.SIGTERM)
	select {
	case <-done:
		return
	case <-time.After(grace):
		_ = killChildProcess(cmd)
		<-done
	}
}

func terminateChildAndDrain(cmd *exec.Cmd, done <-chan error, frames <-chan childFrame, decodeErrs <-chan error, grace time.Duration) {
	if cmd.Process == nil {
		return
	}
	_ = signalChildProcess(cmd, syscall.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	timerC := timer.C
	for {
		select {
		case <-done:
			return
		case _, ok := <-frames:
			if !ok {
				frames = nil
			}
		case <-decodeErrs:
			decodeErrs = nil
		case <-timerC:
			_ = killChildProcess(cmd)
			timerC = nil
		}
	}
}

func childExitError(err error, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	if stderr != "" {
		return fmt.Errorf("child failed: %w: %s", err, stderr)
	}
	return fmt.Errorf("child failed: %w", err)
}
