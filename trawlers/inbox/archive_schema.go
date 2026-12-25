// Package inbox archives files, links, notes, and voice memos dropped from
// the iPhone Share Sheet, App Intents, staged import batches, or the CLI into
// one local SQLite archive with immutable originals on disk and a replaceable
// local text-extraction seam.
package inbox

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const inboxArchiveSchema = `
CREATE TABLE IF NOT EXISTS inbox_items (
  item_identifier TEXT PRIMARY KEY,
  canonical_reference TEXT NOT NULL UNIQUE,
  client_item_identifier TEXT NOT NULL DEFAULT '',
  dropped_at_unix INTEGER NOT NULL,
  source_device_name TEXT NOT NULL DEFAULT '',
  source_application_name TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  user_note TEXT NOT NULL DEFAULT '',
  original_filename TEXT NOT NULL DEFAULT '',
  stored_original_relative_path TEXT NOT NULL DEFAULT '',
  mime_type TEXT NOT NULL DEFAULT '',
  source_url TEXT NOT NULL DEFAULT '',
  plain_text TEXT NOT NULL DEFAULT '',
  content_byte_count INTEGER NOT NULL DEFAULT 0,
  content_sha256_hex TEXT NOT NULL DEFAULT '',
  tags_json TEXT NOT NULL DEFAULT '',
  import_origin TEXT NOT NULL DEFAULT '',
  created_at_unix INTEGER NOT NULL,
  updated_at_unix INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbox_items_dropped_at ON inbox_items(dropped_at_unix DESC);
CREATE INDEX IF NOT EXISTS idx_inbox_items_client_id ON inbox_items(client_item_identifier);
CREATE INDEX IF NOT EXISTS idx_inbox_items_sha256 ON inbox_items(content_sha256_hex);

CREATE TABLE IF NOT EXISTS inbox_item_extractions (
  item_identifier TEXT PRIMARY KEY REFERENCES inbox_items(item_identifier) ON DELETE CASCADE,
  extracted_text TEXT NOT NULL DEFAULT '',
  extractor_name TEXT NOT NULL DEFAULT '',
  extractor_version TEXT NOT NULL DEFAULT '',
  extracted_at_unix INTEGER NOT NULL DEFAULT 0,
  extraction_status TEXT NOT NULL DEFAULT 'pending_extractor',
  extraction_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_inbox_item_extractions_status ON inbox_item_extractions(extraction_status);

CREATE TABLE IF NOT EXISTS inbox_item_triage (
  item_identifier TEXT PRIMARY KEY REFERENCES inbox_items(item_identifier) ON DELETE CASCADE,
  triage_status TEXT NOT NULL DEFAULT 'unfiled',
  triage_note TEXT NOT NULL DEFAULT '',
  triaged_at_unix INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_inbox_item_triage_status ON inbox_item_triage(triage_status);

CREATE VIRTUAL TABLE IF NOT EXISTS inbox_search USING fts5(reference UNINDEXED, body);

CREATE TABLE IF NOT EXISTS inbox_imports (
  name TEXT PRIMARY KEY,
  import_kind TEXT NOT NULL DEFAULT '',
  source_path TEXT NOT NULL DEFAULT '',
  imported_at TEXT NOT NULL DEFAULT '',
  items_added INTEGER NOT NULL DEFAULT 0,
  items_updated INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS inbox_update_completion (
  singleton INTEGER PRIMARY KEY,
  completed_time TEXT NOT NULL
);
`

// inboxItemIdentifier is the validated, filesystem-safe canonical identifier
// for one archived inbox item. Its canonical archive reference is
// "inbox:item/<item_identifier>".
type inboxItemIdentifier string

// inboxExtractionStatus records the derived content extraction state for an
// archived inbox item.
type inboxExtractionStatus string

const (
	inboxExtractionStatusExtracted        inboxExtractionStatus = "extracted"
	inboxExtractionStatusPendingExtractor inboxExtractionStatus = "pending_extractor"
	inboxExtractionStatusFailed           inboxExtractionStatus = "failed"
	inboxExtractionStatusNotNeeded        inboxExtractionStatus = "not_needed"
)

// inboxTriageStatus records the human or agent triage state for an archived
// inbox item.
type inboxTriageStatus string

const (
	inboxTriageStatusUnfiled  inboxTriageStatus = "unfiled"
	inboxTriageStatusFiled    inboxTriageStatus = "filed"
	inboxTriageStatusArchived inboxTriageStatus = "archived"
)

const (
	inboxRegisteredTrawlerName        = "inbox"
	inboxItemCanonicalReferencePrefix = "inbox:item/"
	inboxDetailAnchorIdentifier       = "inbox-details"

	inboxImportBinaryProtobufFileName = "import.pb"
	inboxImportPrototextFileName      = "import.txtpb"
	inboxImportJSONFileName           = "import.json"
)

var (
	safeInboxClientIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
	sha256HexStringPattern           = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// storedInboxItemExtraction holds the disposable, regenerable extraction row
// stored in inbox_item_extractions.
type storedInboxItemExtraction struct {
	extractedText    string
	extractorName    string
	extractorVersion string
	extractedAtUnix  int64
	extractionStatus inboxExtractionStatus
	extractionError  string
}

// storedInboxItemTriage holds the triage state stored in inbox_item_triage.
type storedInboxItemTriage struct {
	triageStatus  inboxTriageStatus
	triageNote    string
	triagedAtUnix int64
}

// storedInboxItemRecord is one archived inbox item together with its separate
// derived extraction provenance and current triage state.
type storedInboxItemRecord struct {
	itemIdentifier             inboxItemIdentifier
	canonicalReference         string
	clientItemIdentifier       string
	droppedAtUnix              int64
	sourceDeviceName           string
	sourceApplicationName      string
	title                      string
	userNote                   string
	originalFilename           string
	storedOriginalRelativePath string
	mimeType                   string
	sourceURL                  string
	plainText                  string
	contentByteCount           int64
	contentSHA256Hex           string
	tags                       []string
	importOrigin               string
	createdAtUnix              int64
	updatedAtUnix              int64
	extraction                 storedInboxItemExtraction
	triage                     storedInboxItemTriage
}

type sqlQueryRunner interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func ensureInboxArchiveSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, inboxArchiveSchema)
	return err
}

func canonicalReferenceForInboxItem(identifier inboxItemIdentifier) string {
	return inboxItemCanonicalReferencePrefix + string(identifier)
}

func inboxItemIdentifierFromCanonicalReference(reference string) (inboxItemIdentifier, bool) {
	trimmed := strings.TrimSpace(reference)
	rawID, ok := strings.CutPrefix(trimmed, inboxItemCanonicalReferencePrefix)
	if !ok {
		return "", false
	}
	normalized := strings.ToLower(strings.TrimSpace(rawID))
	if normalized == "" || !safeInboxClientIdentifierPattern.MatchString(normalized) {
		return "", false
	}
	return inboxItemIdentifier(normalized), true
}

func parseInboxTriageStatus(raw string) (inboxTriageStatus, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(inboxTriageStatusUnfiled):
		return inboxTriageStatusUnfiled, nil
	case string(inboxTriageStatusFiled):
		return inboxTriageStatusFiled, nil
	case string(inboxTriageStatusArchived):
		return inboxTriageStatusArchived, nil
	default:
		return "", fmt.Errorf("triage status %q must be unfiled, filed, or archived", raw)
	}
}

func inboxTriageStatusDisplayLabel(status inboxTriageStatus) string {
	switch status {
	case inboxTriageStatusUnfiled:
		return "Unfiled"
	case inboxTriageStatusFiled:
		return "Filed"
	case inboxTriageStatusArchived:
		return "Archived"
	default:
		return "Unfiled"
	}
}

func inboxExtractionStatusDisplayLabel(status inboxExtractionStatus) string {
	switch status {
	case inboxExtractionStatusExtracted:
		return "Extracted"
	case inboxExtractionStatusPendingExtractor:
		return "Pending extractor"
	case inboxExtractionStatusFailed:
		return "Failed"
	case inboxExtractionStatusNotNeeded:
		return "Not needed"
	default:
		return string(status)
	}
}

func deterministicInboxDigestHex(parts ...string) string {
	hasher := sha256.New()
	for _, part := range parts {
		_, _ = hasher.Write([]byte(part))
		_, _ = hasher.Write([]byte{0})
	}
	return hex.EncodeToString(hasher.Sum(nil))[:24]
}

func encodeInboxTagsJSON(tags []string) string {
	cleaned := normalizeInboxTags(tags)
	if len(cleaned) == 0 {
		return ""
	}
	encoded, err := json.Marshal(cleaned)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func decodeInboxTagsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var parsed []string
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil
	}
	return normalizeInboxTags(parsed)
}

func normalizeInboxTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	cleaned := make([]string, 0, len(tags))
	for _, rawTag := range tags {
		tag := strings.TrimSpace(rawTag)
		if tag == "" {
			continue
		}
		key := strings.ToLower(tag)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, tag)
	}
	return cleaned
}

const selectStoredInboxItemsSQL = `
SELECT
  i.item_identifier,
  i.canonical_reference,
  i.client_item_identifier,
  i.dropped_at_unix,
  i.source_device_name,
  i.source_application_name,
  i.title,
  i.user_note,
  i.original_filename,
  i.stored_original_relative_path,
  i.mime_type,
  i.source_url,
  i.plain_text,
  i.content_byte_count,
  i.content_sha256_hex,
  i.tags_json,
  i.import_origin,
  i.created_at_unix,
  i.updated_at_unix,
  COALESCE(e.extracted_text, ''),
  COALESCE(e.extractor_name, ''),
  COALESCE(e.extractor_version, ''),
  COALESCE(e.extracted_at_unix, 0),
  COALESCE(e.extraction_status, 'pending_extractor'),
  COALESCE(e.extraction_error, ''),
  COALESCE(t.triage_status, 'unfiled'),
  COALESCE(t.triage_note, ''),
  COALESCE(t.triaged_at_unix, 0)
FROM inbox_items i
LEFT JOIN inbox_item_extractions e ON e.item_identifier = i.item_identifier
LEFT JOIN inbox_item_triage t ON t.item_identifier = i.item_identifier
`

func readStoredInboxItemRecords(ctx context.Context, runner sqlQueryRunner, whereAndOrderClause string, arguments ...any) ([]storedInboxItemRecord, error) {
	rows, err := runner.QueryContext(ctx, selectStoredInboxItemsSQL+" "+whereAndOrderClause, arguments...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var items []storedInboxItemRecord
	for rows.Next() {
		var (
			item                storedInboxItemRecord
			itemIDText          string
			tagsJSON            string
			extractionStatusRaw string
			triageStatusRaw     string
		)
		if err := rows.Scan(
			&itemIDText,
			&item.canonicalReference,
			&item.clientItemIdentifier,
			&item.droppedAtUnix,
			&item.sourceDeviceName,
			&item.sourceApplicationName,
			&item.title,
			&item.userNote,
			&item.originalFilename,
			&item.storedOriginalRelativePath,
			&item.mimeType,
			&item.sourceURL,
			&item.plainText,
			&item.contentByteCount,
			&item.contentSHA256Hex,
			&tagsJSON,
			&item.importOrigin,
			&item.createdAtUnix,
			&item.updatedAtUnix,
			&item.extraction.extractedText,
			&item.extraction.extractorName,
			&item.extraction.extractorVersion,
			&item.extraction.extractedAtUnix,
			&extractionStatusRaw,
			&item.extraction.extractionError,
			&triageStatusRaw,
			&item.triage.triageNote,
			&item.triage.triagedAtUnix,
		); err != nil {
			return nil, err
		}
		item.itemIdentifier = inboxItemIdentifier(itemIDText)
		item.tags = decodeInboxTagsJSON(tagsJSON)
		item.extraction.extractionStatus = inboxExtractionStatus(extractionStatusRaw)
		item.triage.triageStatus = inboxTriageStatus(triageStatusRaw)
		items = append(items, item)
	}
	return items, rows.Err()
}

func readStoredInboxItemByIdentifier(ctx context.Context, runner sqlQueryRunner, identifier inboxItemIdentifier) (storedInboxItemRecord, bool, error) {
	items, err := readStoredInboxItemRecords(ctx, runner, "WHERE i.item_identifier = ? LIMIT 1", string(identifier))
	if err != nil {
		return storedInboxItemRecord{}, false, err
	}
	if len(items) == 0 {
		return storedInboxItemRecord{}, false, nil
	}
	return items[0], true, nil
}

func readStoredInboxItemByClientIdentifier(ctx context.Context, runner sqlQueryRunner, clientIdentifier string) (storedInboxItemRecord, bool, error) {
	trimmed := strings.TrimSpace(clientIdentifier)
	if trimmed == "" {
		return storedInboxItemRecord{}, false, nil
	}
	items, err := readStoredInboxItemRecords(ctx, runner, "WHERE i.client_item_identifier = ? LIMIT 1", trimmed)
	if err != nil {
		return storedInboxItemRecord{}, false, err
	}
	if len(items) == 0 {
		return storedInboxItemRecord{}, false, nil
	}
	return items[0], true, nil
}

func upsertInboxItemExtractionRecord(
	ctx context.Context,
	runner sqlQueryRunner,
	identifier inboxItemIdentifier,
	extraction storedInboxItemExtraction,
) error {
	_, err := runner.ExecContext(ctx, `
		INSERT INTO inbox_item_extractions(
			item_identifier, extracted_text, extractor_name, extractor_version,
			extracted_at_unix, extraction_status, extraction_error
		) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(item_identifier) DO UPDATE SET
			extracted_text = excluded.extracted_text,
			extractor_name = excluded.extractor_name,
			extractor_version = excluded.extractor_version,
			extracted_at_unix = excluded.extracted_at_unix,
			extraction_status = excluded.extraction_status,
			extraction_error = excluded.extraction_error`,
		string(identifier),
		extraction.extractedText,
		extraction.extractorName,
		extraction.extractorVersion,
		extraction.extractedAtUnix,
		string(extraction.extractionStatus),
		extraction.extractionError,
	)
	return err
}

func upsertInboxItemTriageRecord(
	ctx context.Context,
	runner sqlQueryRunner,
	identifier inboxItemIdentifier,
	triage storedInboxItemTriage,
) error {
	_, err := runner.ExecContext(ctx, `
		INSERT INTO inbox_item_triage(item_identifier, triage_status, triage_note, triaged_at_unix)
		VALUES(?,?,?,?)
		ON CONFLICT(item_identifier) DO UPDATE SET
			triage_status = excluded.triage_status,
			triage_note = excluded.triage_note,
			triaged_at_unix = excluded.triaged_at_unix`,
		string(identifier),
		string(triage.triageStatus),
		triage.triageNote,
		triage.triagedAtUnix,
	)
	return err
}

func rebuildInboxItemSearchEntry(ctx context.Context, runner sqlQueryRunner, item storedInboxItemRecord) error {
	if _, err := runner.ExecContext(ctx, "DELETE FROM inbox_search WHERE reference = ?", item.canonicalReference); err != nil {
		return err
	}
	_, err := runner.ExecContext(ctx,
		"INSERT INTO inbox_search(reference, body) VALUES(?, ?)",
		item.canonicalReference,
		inboxItemSearchableText(item),
	)
	return err
}

func recordInboxUpdateCompletion(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx,
		"INSERT INTO inbox_update_completion VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET completed_time=excluded.completed_time",
		prototext.Format(timestamppb.Now()))
	return err
}

func recordAppliedInboxImport(
	ctx context.Context,
	runner sqlQueryRunner,
	name string,
	importKind string,
	sourcePath string,
	itemsAdded uint64,
	itemsUpdated uint64,
) error {
	_, err := runner.ExecContext(ctx, `
		INSERT INTO inbox_imports(name, import_kind, source_path, imported_at, items_added, items_updated)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET
			import_kind = excluded.import_kind,
			source_path = excluded.source_path,
			imported_at = excluded.imported_at,
			items_added = excluded.items_added,
			items_updated = excluded.items_updated`,
		name, importKind, sourcePath, time.Now().UTC().Format(time.RFC3339), int64(itemsAdded), int64(itemsUpdated))
	return err
}

func inboxImportWasApplied(ctx context.Context, runner interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, name string) (bool, error) {
	var applied int
	err := runner.QueryRowContext(ctx, "SELECT 1 FROM inbox_imports WHERE name = ?", name).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// inboxArchiveCursor returns a deterministic revision cursor reflecting all
// archived inbox items, derived extractions, triage updates, and imports so
// core index.db refreshes whenever any inbox item is added, re-extracted, or
// triaged.
func inboxArchiveCursor(ctx context.Context, db *sql.DB) (string, error) {
	var (
		itemCount          int64
		maxItemUpdated     int64
		extractedCount     int64
		maxExtractedAt     int64
		maxTriagedAt       int64
		importCount        int64
		triageSignature    string
		extractionStatuses string
		extractedTextBytes int64
		triageNoteBytes    int64
	)
	if err := db.QueryRowContext(ctx, `
		SELECT
			(SELECT count(*) FROM inbox_items),
			COALESCE((SELECT max(updated_at_unix) FROM inbox_items), 0),
			(SELECT count(*) FROM inbox_item_extractions WHERE extraction_status = 'extracted'),
			COALESCE((SELECT max(extracted_at_unix) FROM inbox_item_extractions), 0),
			COALESCE((SELECT max(triaged_at_unix) FROM inbox_item_triage), 0),
			(SELECT count(*) FROM inbox_imports),
			COALESCE((SELECT group_concat(triage_status || ':' || cnt, ',') FROM (SELECT triage_status, count(*) AS cnt FROM inbox_item_triage GROUP BY triage_status ORDER BY triage_status)), ''),
			COALESCE((SELECT group_concat(extraction_status || ':' || cnt, ',') FROM (SELECT extraction_status, count(*) AS cnt FROM inbox_item_extractions GROUP BY extraction_status ORDER BY extraction_status)), ''),
			COALESCE((SELECT sum(length(extracted_text)) FROM inbox_item_extractions), 0),
			COALESCE((SELECT sum(length(triage_note)) FROM inbox_item_triage), 0)`,
	).Scan(
		&itemCount,
		&maxItemUpdated,
		&extractedCount,
		&maxExtractedAt,
		&maxTriagedAt,
		&importCount,
		&triageSignature,
		&extractionStatuses,
		&extractedTextBytes,
		&triageNoteBytes,
	); err != nil {
		return "", fmt.Errorf("read inbox archive cursor: %w", err)
	}
	digest := deterministicInboxDigestHex(
		triageSignature,
		extractionStatuses,
		fmt.Sprintf("%d:%d", extractedTextBytes, triageNoteBytes),
	)
	return fmt.Sprintf("inbox:n%d:u%d:e%d:et%d:tt%d:im%d:%s",
		itemCount, maxItemUpdated, extractedCount, maxExtractedAt, maxTriagedAt, importCount, digest[:8]), nil
}
