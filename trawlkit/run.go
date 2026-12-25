package trawlkit

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/output"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	worker "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/worker"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

var buildVersion = "dev"

type runOptions struct {
	stdout       io.Writer
	stderr       io.Writer
	stdin        io.Reader
	childRequest *worker.Request
	readTimeout  time.Duration
}

type runner struct {
	opts runOptions
}

type executionResult struct {
	updateReport                                   *update.TrawlerArchiveUpdateReport
	trawlerCommandResponse                         *command.TrawlerCommandResponse
	localShortReferencesByCanonicalRecordReference []CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference
	trawlerCommandRenderContext                    render.TrawlerCommandRenderContext
	err                                            error
}

// ExecuteTrawlerWireChild runs the private child side of the supervised
// trawler worker protocol. args start after HiddenWireSubcommand.
func ExecuteTrawlerWireChild(args []string, trawlers []Trawler) int {
	r := runner{opts: defaultRunOptions()}
	ctx, stop := contextEndingOnInterruptOrTermination(context.Background())
	defer stop()
	return r.runWireChild(ctx, args, trawlers)
}

func defaultRunOptions() runOptions {
	stdout, stderr := output.ProcessOutputStreams()
	return runOptions{
		stdout:      stdout,
		stderr:      stderr,
		stdin:       os.Stdin,
		readTimeout: DefaultReadTimeout,
	}
}

func contextEndingOnInterruptOrTermination(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}
