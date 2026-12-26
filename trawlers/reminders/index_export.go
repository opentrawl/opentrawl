package reminders

import (
	"context"
	"strings"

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
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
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

	var filter string
	var args []any
	if !batch.CompleteSnapshotReplacement {
		filter = "WHERE reference IN (" + trawlkit.ChangedArchiveReferencesSQL + ") "
		args = append(args, since)
	}
	lists, err := readStoredReminderLists(ctx, tx, filter+"ORDER BY lower(title) ASC, canonical_identifier ASC", args...)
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

	items, err := readStoredReminderItems(ctx, tx, filter+"ORDER BY last_modified_unix ASC, canonical_identifier ASC", args...)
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

	if err := tx.Commit(); err != nil {
		return err
	}
	batch.Upserts = upserts
	batch.ShortReferenceOnlyEntries = shortRefOnly
	return emit(batch)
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
