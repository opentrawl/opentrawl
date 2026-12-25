package photos

import (
	"context"

	"github.com/opentrawl/opentrawl/trawlers/photos/internal/photosarchive"
	"github.com/opentrawl/opentrawl/trawlkit"
	photosstep "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/photos/step"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (c *Crawler) Status(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*status.TrawlerStatusResponse, error) {
	archiveStatus := &status.TrawlerArchiveStatus{}
	response := &status.TrawlerStatusResponse{TrawlerArchiveStatus: archiveStatus}
	archive, archiveExists, err := photosarchive.UseExistingPhotosArchive(ctx, req.OpenedTrawlerArchiveStore)
	if err != nil || !archiveExists {
		return response, err
	}
	lastRuns, err := archive.ReadPhotosStepLastRuns(ctx)
	if err != nil {
		return nil, err
	}
	currentAppleLibraryPhotoCount, err := archive.CountCurrentAppleLibraryPhotos(ctx)
	if err != nil {
		return nil, err
	}
	newestCaptureTime, err := archive.NewestCurrentAppleLibraryPhotoCaptureTime(ctx)
	if err != nil {
		return nil, err
	}
	weeklyHistory, err := archive.ReadCurrentAppleLibraryPhotoWeeklyHistory(ctx)
	if err != nil {
		return nil, err
	}
	archiveStatus.ArchiveContentCountsAfterLastSuccessfullyCompletedUpdate = []*status.ArchiveContentCountAfterLastSuccessfullyCompletedUpdate{{
		ArchiveContentKindName: "apple_library_photos",
		ArchiveContentCount:    currentAppleLibraryPhotoCount,
	}}
	archiveStatus.TrawlerArchiveCanAnswerCurrentCommands = true
	if !newestCaptureTime.IsZero() {
		archiveStatus.NewestArchivedRecordTime = timestamppb.New(newestCaptureTime)
	}
	if currentAppleLibraryPhotoCount > 0 || len(weeklyHistory.WeeklyCounts) > 0 || weeklyHistory.UndatedPhotoCount > 0 {
		protoHistory := &status.ArchiveWeeklyHistory{
			UndatedRecordCount: weeklyHistory.UndatedPhotoCount,
		}
		if !weeklyHistory.OldestCaptureTimeUTC.IsZero() {
			protoHistory.OldestArchivedRecordTime = timestamppb.New(weeklyHistory.OldestCaptureTimeUTC)
		}
		for _, bucket := range weeklyHistory.WeeklyCounts {
			protoHistory.WeeklyRecordCountsInChronologicalOrder = append(
				protoHistory.WeeklyRecordCountsInChronologicalOrder,
				&status.ArchiveWeeklyRecordCount{
					UtcWeekStartUnixSeconds: bucket.UTCWeekStartUnixSeconds,
					RecordCount:             bucket.RecordCount,
				},
			)
		}
		archiveStatus.ArchiveWeeklyHistory = protoHistory
	}
	lastAppleLibraryRead := lastRuns[photosstep.PhotosStepName_PHOTOS_STEP_NAME_READ_APPLE_LIBRARY]
	if lastAppleLibraryRead.LastRunStopReason == photosstep.PhotosStepRunStopReason_PHOTOS_STEP_RUN_STOP_REASON_NOTHING_PENDING {
		archiveStatus.LastSuccessfullyCompletedArchiveUpdateTime = timestamppb.New(lastAppleLibraryRead.LastRunFinishedTime)
	}
	return response, nil
}
