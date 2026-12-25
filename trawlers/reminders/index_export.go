package reminders

import (
	"context"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
)

// ExportArchiveIndexChanges emits all archived reminders into core index.db
// with ARCHIVE_RECORD_KIND_REMINDER and registers reminder lists as short-ref
// targets so `trawl open` resolves both reminders and lists cleanly.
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
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
		return err
	}
	nextCursor, err := remindersArchiveCursor(ctx, db)
	if err != nil {
		return err
	}
	if sinceOpaqueCursor != "" && sinceOpaqueCursor == nextCursor {
		return nil
	}

	lists, err := readStoredReminderLists(ctx, db, "ORDER BY lower(title) ASC, canonical_identifier ASC")
	if err != nil {
		return err
	}
	shortRefOnly := make([]*indexcontract.ShortReferenceOnlyRegistrationEntry, 0, len(lists))
	for _, list := range lists {
		canonical := trawlkit.NewCanonicalArchiveRecordReference(list.reference)
		shortRefOnly = append(shortRefOnly, &indexcontract.ShortReferenceOnlyRegistrationEntry{
			StableRecordReference:   canonical,
			ResolvedRecordReference: canonical,
		})
	}

	items, err := readStoredReminderItems(ctx, db, "ORDER BY last_modified_unix ASC, canonical_identifier ASC")
	if err != nil {
		return err
	}
	upserts := make([]*indexcontract.IndexedArchiveRecordUpsert, 0, len(items))
	for _, item := range items {
		canonical := trawlkit.NewCanonicalArchiveRecordReference(item.reference)
		conversationID := item.reference
		if item.listCanonicalIdentifier != "" {
			conversationID = canonicalReminderListReference(item.listCanonicalIdentifier)
		}
		occurredUnix, hasTimeOfDay := reminderPrimaryAssociatedUnix(item)

		var observedLabels []string
		if item.listTitle != "" {
			observedLabels = append(observedLabels, item.listTitle)
		}
		statusLabels := reminderStatusLabels(item)

		bodyText := strings.TrimSpace(item.notes)
		if bodyText == "" {
			bodyText = reminderConciseSummaryLine(item)
		}

		upserts = append(upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordAnchor:                   trawlkit.NewRecordAnchorIdentifier(reminderDetailAnchorIdentifier),
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_REMINDER,
			ConversationOrThreadIdentifier: conversationID,
			DisplayContextTitle:            item.listTitle,
			OccurredUnixSeconds:            occurredUnix,
			HasOccurredTime:                occurredUnix > 0,
			HasTimeOfDay:                   hasTimeOfDay,
			UtcOffsetSeconds:               item.utcOffsetSeconds,
			Title:                          reminderDisplayTitle(item.title),
			BodyText:                       bodyText,
			MetadataText:                   reminderSearchableMetadata(item.record, item.contributingSourceOrigins),
			ObservedSourceLabels:           observedLabels,
			StatusLabels:                   statusLabels,
		})
	}

	return emit(&indexcontract.ArchiveIndexChangeBatch{
		Upserts:                     upserts,
		ShortReferenceOnlyEntries:   shortRefOnly,
		CompleteSnapshotReplacement: true,
		NextOpaqueCursor:            nextCursor,
	})
}

func reminderPrimaryAssociatedUnix(item storedReminderItem) (unixSeconds int64, hasTimeOfDay bool) {
	if item.dueUnix > 0 {
		return item.dueUnix, !item.allDay
	}
	if item.completed && item.completedUnix > 0 {
		return item.completedUnix, true
	}
	if item.lastModifiedUnix > 0 {
		return item.lastModifiedUnix, true
	}
	if item.createdUnix > 0 {
		return item.createdUnix, true
	}
	return 0, false
}

func reminderStatusLabels(item storedReminderItem) []string {
	labels := make([]string, 0, 3)
	if item.completed {
		labels = append(labels, "completed")
	} else {
		labels = append(labels, "open")
	}
	if item.flagged {
		labels = append(labels, "flagged")
	}
	if priorityLabel := item.priority.displayLabel(); priorityLabel != "" {
		labels = append(labels, strings.ToLower(priorityLabel)+" priority")
	}
	return labels
}
