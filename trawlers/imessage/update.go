package imessage

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/imessage/internal/archive"
	"github.com/opentrawl/opentrawl/trawlkit"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
)

func (c *Crawler) Update(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error) {
	req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "messages", Message: "update started"})
	stopProgressEveryThirtySeconds := reportProgressEveryThirtySeconds(req)
	result, err := archive.UpdateInto(ctx, req.OpenedTrawlerArchiveStore)
	stopProgressEveryThirtySeconds()
	if err != nil {
		return nil, err
	}
	logUpdateTimings(req, result)
	req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "messages", Done: int64(result.Messages), Total: int64(result.Messages), Message: "update complete"})
	return &update.TrawlerArchiveUpdateReport{}, nil
}

// reportProgressEveryThirtySeconds shows that a long update still runs. The
// returned function stops the reports and waits until the last one is sent.
func reportProgressEveryThirtySeconds(req *trawlkit.TrawlerCommandExecutionRequest) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "messages", Message: "update still running"})
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func logUpdateTimings(req *trawlkit.TrawlerCommandExecutionRequest, result archive.UpdateResult) {
	_ = req.TrawlerCommandLog.Info("update_done", strings.Join([]string{
		"messages=" + strconv.Itoa(result.Messages),
		"chats=" + strconv.Itoa(result.Chats),
		"participants=" + strconv.Itoa(result.Participants),
		"elapsed_ms=" + elapsedMS(result.TotalElapsed),
	}, " "))
	_ = req.TrawlerCommandLog.Debug("update_phase", strings.Join([]string{
		"source=messages",
		"extract_ms=" + elapsedMS(result.ExtractElapsed),
		"contacts_ms=" + elapsedMS(result.ContactsElapsed),
		"map_ms=" + elapsedMS(result.MapElapsed),
		"write_ms=" + elapsedMS(result.WriteElapsed),
	}, " "))
}

func elapsedMS(value time.Duration) string {
	return strconv.FormatInt(value.Milliseconds(), 10)
}
