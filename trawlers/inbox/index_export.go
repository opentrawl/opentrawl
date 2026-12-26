package inbox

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
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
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
		filter = "WHERE i.canonical_reference IN (" + trawlkit.ChangedArchiveReferencesSQL + ") "
		args = append(args, since)
	}
	items, err := readStoredInboxItemRecords(ctx, tx, filter+"ORDER BY i.dropped_at_unix ASC", args...)
	if err != nil {
		return err
	}

	upserts := make([]*indexcontract.IndexedArchiveRecordUpsert, 0, len(items))
	for _, item := range items {
		canonical := trawlkit.NewCanonicalArchiveRecordReference(item.canonicalReference)
		statusLabels := []string{inboxTriageStatusDisplayLabel(item.triage.triageStatus)}
		switch item.extraction.extractionStatus {
		case inboxExtractionStatusPendingExtractor:
			statusLabels = append(statusLabels, "Pending extraction")
		case inboxExtractionStatusFailed:
			statusLabels = append(statusLabels, "Extraction failed")
		case inboxExtractionStatusExtracted, inboxExtractionStatusNotNeeded:
		default:
		}

		upserts = append(upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordAnchor:                   trawlkit.NewRecordAnchorIdentifier(inboxDetailAnchorIdentifier),
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_INBOX_DOCUMENT,
			ConversationOrThreadIdentifier: item.canonicalReference,
			DisplayContextTitle:            inboxItemSourceContext(item),
			OccurredUnixSeconds:            item.droppedAtUnix,
			HasOccurredTime:                item.droppedAtUnix > 0,
			HasTimeOfDay:                   true,
			Title:                          inboxItemDisplayTitle(item),
			BodyText:                       inboxItemBodyTextForIndexing(item),
			MetadataText:                   inboxItemMetadataTextForIndexing(item),
			ObservedSourceLabels:           append([]string(nil), item.tags...),
			StatusLabels:                   statusLabels,
		})
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	batch.Upserts = upserts
	return emit(batch)
}

func inboxItemMetadataTextForIndexing(item storedInboxItemRecord) string {
	parts := []string{
		string(item.itemIdentifier),
		item.originalFilename,
		item.mimeType,
		item.sourceURL,
		item.sourceApplicationName,
		item.sourceDeviceName,
		string(item.triage.triageStatus),
		item.triage.triageNote,
		item.extraction.extractorName,
		string(item.extraction.extractionStatus),
	}
	parts = append(parts, item.tags...)
	var nonEmpty []string
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return strings.Join(nonEmpty, " ")
}
