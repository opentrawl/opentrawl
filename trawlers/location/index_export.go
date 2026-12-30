package location

import (
	"context"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
)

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
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	batch, since, err := trawlkit.ReadArchiveIndexChanges(ctx, tx, sinceOpaqueCursor)
	if err != nil || batch == nil {
		return err
	}

	var upserts []*indexcontract.IndexedArchiveRecordUpsert

	// 1. Daily location summaries (one bounded record per day).
	var days []locationDailyRollup
	var visitFilter string
	var args []any
	if batch.CompleteSnapshotReplacement {
		days, err = buildLocationDailyRollups(ctx, tx, "", "", 0)
	} else {
		const changedKeys = "(SELECT substr(reference, length(?) + 1) FROM (" + trawlkit.ChangedArchiveReferencesSQL + ") WHERE reference LIKE ?)"
		days, err = readLocationDailyRollups(ctx, tx, 0, "calendar_date IN "+changedKeys, locationReferencePrefixDay, since, locationReferencePrefixDay+"%")
		visitFilter = "WHERE visit_key IN " + changedKeys + " "
		args = append(args, locationReferencePrefixVisit, since, locationReferencePrefixVisit+"%")
	}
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
	visits, err := readStoredLocationVisits(ctx, tx, visitFilter+"ORDER BY arrival_unix ASC", args...)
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

	// Keep links to both observations usable after the visit is completed.
	reports, err := tx.QueryContext(ctx, "SELECT report_key, visit_key FROM location_visit_reports "+visitFilter, args...)
	if err != nil {
		return err
	}
	defer func() { _ = reports.Close() }()
	for reports.Next() {
		var reportKey, visitKey string
		if err := reports.Scan(&reportKey, &visitKey); err != nil {
			return err
		}
		batch.ShortReferenceOnlyEntries = append(batch.ShortReferenceOnlyEntries, &indexcontract.ShortReferenceOnlyRegistrationEntry{
			StableRecordReference:   trawlkit.NewCanonicalArchiveRecordReference(locationVisitReference(reportKey)),
			ResolvedRecordReference: trawlkit.NewCanonicalArchiveRecordReference(locationVisitReference(visitKey)),
		})
	}
	if err := reports.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	batch.Upserts = upserts
	return emit(batch)
}
