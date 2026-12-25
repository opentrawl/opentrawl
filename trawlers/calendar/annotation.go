package calendar

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/calendar/internal/archive"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/output"
	calendarrecord "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/calendar"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

func (c *Crawler) annotateCalendarOwnerOrPurpose(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
) (*command.TrawlerCommandResponse, error) {
	ownerOrPurposeDescription := strings.TrimSpace(req.TrawlerCommandPositionalArguments[1])
	if ownerOrPurposeDescription == "" {
		return nil, output.UsageError{Err: render.DescriptionMustNotBeEmpty()}
	}
	calendarIdentifier, err := calendarIdentifierFromGloballyRoutableTrawlLink(
		ctx,
		req,
		req.TrawlerCommandPositionalArguments[0],
	)
	if err != nil {
		return nil, err
	}
	archiveStore, err := archive.UseExisting(
		ctx,
		req.OpenedTrawlerArchiveStore,
		req.TrawlerArchivePaths.TrawlerArchivePath,
	)
	if err != nil {
		return nil, archiveErr(fmt.Errorf("open archive: %w", err))
	}
	now := time.Now()
	if err := archiveStore.SetCalendarOwnerOrPurposeAnnotation(ctx, calendarIdentifier, ownerOrPurposeDescription, now); err != nil {
		return nil, err
	}
	annotatedCalendar, err := archiveStore.CalendarWithActiveOrFutureEventCount(ctx, calendarIdentifier, now)
	if err != nil {
		return nil, err
	}
	return &command.TrawlerCommandResponse{
		TypedTrawlerCommandResponse: &command.TrawlerCommandResponse_CalendarListResponse{
			CalendarListResponse: &calendarrecord.CalendarListResponse{
				CalendarRecordsInDisplayOrder: []*calendarrecord.CalendarRecord{
					calendarRecordForProduct(annotatedCalendar),
				},
			},
		},
	}, nil
}
