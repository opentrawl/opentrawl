package inbox

import (
	"context"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
)

// ExportArchiveIndexChanges streams all archived inbox documents into core
// index.db so unified search, short references, and the Mac app index them
// under ARCHIVE_RECORD_KIND_INBOX_DOCUMENT without opening inbox.db directly.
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
	nextCursor, err := inboxArchiveCursor(ctx, db)
	if err != nil {
		return err
	}
	if sinceOpaqueCursor != "" && sinceOpaqueCursor == nextCursor {
		return nil
	}

	items, err := readStoredInboxItemRecords(ctx, db, "ORDER BY i.dropped_at_unix ASC")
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

	return emit(&indexcontract.ArchiveIndexChangeBatch{
		Upserts:                     upserts,
		CompleteSnapshotReplacement: true,
		NextOpaqueCursor:            nextCursor,
	})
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
