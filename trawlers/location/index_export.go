package location

import (
	"context"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
)

// ExportArchiveIndexChanges emits bounded, high-signal location records into
// the unified OpenTrawl index.db:
//   - One daily location summary per archived calendar day (location:day/YYYY-MM-DD)
//   - One record per observed place visit (location:visit/<visit_key>)
//
// Raw GPS ticks remain exclusively in location.db so track exports have full
// second-by-second resolution without flooding index.db or embeddings.
func (*App) ExportArchiveIndexChanges(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	sinceOpaqueCursor string,
	emit func(*indexcontract.ArchiveIndexChangeBatch) error,
) error {
	if req.OpenedTrawlerArchiveStore == nil {
		return nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return err
	}
	nextCursor, err := locationArchiveCursor(ctx, db)
	if err != nil {
		return err
	}
	if sinceOpaqueCursor != "" && sinceOpaqueCursor == nextCursor {
		return nil
	}

	var upserts []*indexcontract.IndexedArchiveRecordUpsert

	// 1. Daily location summaries (one bounded record per day).
	days, err := buildLocationDailyRollups(ctx, db, "", "", 0)
	if err != nil {
		return err
	}
	for _, day := range days {
		dayStart, parseErr := time.Parse("2006-01-02", day.calendarDate)
		if parseErr != nil {
			continue
		}
		ref := locationDayReference(day.calendarDate)
		canonical := trawlkit.NewCanonicalArchiveRecordReference(ref)
		title := locationDayTitle(day)
		facts := locationDaySummaryFacts(day)
		contextTitle := day.primaryPlaceHeadline()
		if contextTitle == "" {
			contextTitle = "Daily location"
		}
		upserts = append(upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordAnchor:                   trawlkit.NewRecordAnchorIdentifier(locationDetailAnchorIdentifier),
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_LOCATION_RECORD,
			ConversationOrThreadIdentifier: ref,
			DisplayContextTitle:            contextTitle,
			OccurredUnixSeconds:            dayStart.UTC().Unix(),
			HasOccurredTime:                true,
			HasTimeOfDay:                   false,
			Title:                          title,
			BodyText:                       strings.Join(facts, " · "),
			MetadataText:                   locationDaySearchableText(day),
		})
	}

	// 2. Observed place visits (location:visit/<visit_key>).
	visits, err := readStoredLocationVisits(ctx, db, "ORDER BY arrival_unix ASC")
	if err != nil {
		return err
	}
	for _, visit := range visits {
		ref := visit.canonicalReference()
		canonical := trawlkit.NewCanonicalArchiveRecordReference(ref)
		title := locationVisitTitle(visit)
		facts := locationVisitSummaryFacts(visit)
		contextTitle := locationVisitRegionText(visit)
		if contextTitle == "" {
			contextTitle = visit.sourceName
		}
		upserts = append(upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordAnchor:                   trawlkit.NewRecordAnchorIdentifier(locationDetailAnchorIdentifier),
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_LOCATION_RECORD,
			ConversationOrThreadIdentifier: ref,
			DisplayContextTitle:            contextTitle,
			OccurredUnixSeconds:            visit.arrivalUnix,
			HasOccurredTime:                visit.arrivalUnix > 0,
			HasTimeOfDay:                   true,
			EndUnixSeconds:                 visit.departureUnix,
			HasEndTime:                     visit.hasCompletedDeparture(),
			Title:                          title,
			BodyText:                       strings.Join(facts, " · "),
			MetadataText:                   locationVisitSearchableText(visit),
		})
	}

	return emit(&indexcontract.ArchiveIndexChangeBatch{
		Upserts:                     upserts,
		CompleteSnapshotReplacement: true,
		NextOpaqueCursor:            nextCursor,
	})
}
