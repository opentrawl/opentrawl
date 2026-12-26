package inbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	contract "github.com/opentrawl/opentrawl/trawlers/inbox/proto/trawl/inbox"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/mobilelog"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// MaxInboxBatchPayloadBytes is the maximum accepted binary protobuf size of
	// one HTTP-staged InboxDropBatch (64 MiB).
	MaxInboxBatchPayloadBytes = 64 << 20
	// MaxInboxItemContentBytes is the maximum accepted raw payload byte length
	// of one dropped item inside a batch or CLI add (50 MiB).
	MaxInboxItemContentBytes = 50 << 20

	maxSafeOriginalFilenameBytes = 160
)

// ErrInvalidInboxBatch marks caller-supplied batch validation failures so HTTP
// endpoints can return 400 client errors separately from 500 storage errors.
var ErrInvalidInboxBatch = errors.New("invalid inbox ingest batch")

// InboxImportsDirectoryForStateRoot is where the archive HTTP ingest endpoint
// or local tools stage immutable InboxDropBatch payloads for replay.
func InboxImportsDirectoryForStateRoot(stateRoot string) string {
	return filepath.Join(stateRoot, inboxRegisteredTrawlerName, "imports")
}

func inboxArchiveDirectoryForRequest(req *trawlkit.TrawlerCommandExecutionRequest) string {
	if dir := strings.TrimSpace(req.TrawlerArchivePaths.TrawlerArchiveDirectoryPath); dir != "" {
		return dir
	}
	return filepath.Dir(req.TrawlerArchivePaths.TrawlerArchivePath)
}

func inboxOriginalsDirectoryForArchiveDir(archiveDir string) string {
	return filepath.Join(archiveDir, "originals")
}

func StageInboxDropBatchBinaryImport(
	importsDirectory string,
	batch *contract.InboxDropBatch,
) (batchIdentifier string, duplicate bool, err error) {
	if err := validateInboxDropBatch(batch); err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrInvalidInboxBatch, err)
	}
	if batch.GetLogPosition().GetHistorical() {
		return "", false, mobilelog.ErrInvalidPosition
	}
	return mobilelog.Append(importsDirectory, batch)
}

func validateInboxDropBatch(batch *contract.InboxDropBatch) error {
	if batch == nil {
		return errors.New("inbox drop batch is empty")
	}
	if batch.GetExportedAt() == nil || batch.GetExportedAt().CheckValid() != nil {
		return errors.New("exported_at is required")
	}
	if strings.TrimSpace(batch.GetDeviceName()) == "" {
		return errors.New("device_name is required")
	}
	if len(batch.GetItems()) == 0 {
		return errors.New("items must contain at least one inbox drop item")
	}
	var totalContentBytes int64
	for index, item := range batch.GetItems() {
		if err := validateInboxDropItem(item); err != nil {
			return fmt.Errorf("items[%d]: %w", index, err)
		}
		totalContentBytes += int64(len(item.GetContentBytes()))
		if totalContentBytes > MaxInboxBatchPayloadBytes {
			return fmt.Errorf("total batch content bytes exceed %d byte limit", MaxInboxBatchPayloadBytes)
		}
	}
	return nil
}

func validateInboxDropItem(item *contract.InboxDropItem) error {
	if item == nil {
		return errors.New("item is empty")
	}
	if item.GetDroppedAt() != nil && item.GetDroppedAt().CheckValid() != nil {
		return errors.New("dropped_at is invalid")
	}
	if len(item.GetContentBytes()) > MaxInboxItemContentBytes {
		return fmt.Errorf("content_bytes (%d bytes) exceeds %d byte limit", len(item.GetContentBytes()), MaxInboxItemContentBytes)
	}
	hasPayload := len(item.GetContentBytes()) > 0 ||
		strings.TrimSpace(item.GetPlainText()) != "" ||
		strings.TrimSpace(item.GetSourceUrl()) != "" ||
		strings.TrimSpace(item.GetUserNote()) != "" ||
		strings.TrimSpace(item.GetTitle()) != "" ||
		strings.TrimSpace(item.GetOriginalFilename()) != ""
	if !hasPayload {
		return errors.New("item must include content_bytes, plain_text, source_url, user_note, title, or original_filename")
	}
	declaredSHA := strings.ToLower(strings.TrimSpace(item.GetContentSha256Hex()))
	if declaredSHA != "" {
		if !sha256HexStringPattern.MatchString(declaredSHA) {
			return errors.New("content_sha256_hex must be a 64-character hex SHA-256 digest")
		}
		if len(item.GetContentBytes()) > 0 {
			actual := sha256.Sum256(item.GetContentBytes())
			if hex.EncodeToString(actual[:]) != declaredSHA {
				return errors.New("content_sha256_hex does not match content_bytes")
			}
		}
	}
	return nil
}

func decodeInboxDropBatchFile(filePath string) (*contract.InboxDropBatch, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}
	if info.Size() > MaxInboxBatchPayloadBytes {
		return nil, fmt.Errorf("batch file %s (%d bytes) exceeds %d byte limit", filepath.Base(filePath), info.Size(), MaxInboxBatchPayloadBytes)
	}
	encoded, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	batch := &contract.InboxDropBatch{}
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".pb":
		if err := proto.Unmarshal(encoded, batch); err != nil {
			return nil, err
		}
	case ".json":
		if err := protojson.Unmarshal(encoded, batch); err != nil {
			return nil, err
		}
	default:
		if err := prototext.Unmarshal(encoded, batch); err != nil {
			if jsonErr := protojson.Unmarshal(encoded, batch); jsonErr != nil {
				return nil, err
			}
		}
	}
	if err := validateInboxDropBatch(batch); err != nil {
		return nil, err
	}
	return batch, nil
}

type pendingInboxBatchDrop struct {
	name          string
	directoryPath string
	retained      bool
	batch         *contract.InboxDropBatch
}

type inboxArchiveUpdateStatistics struct {
	itemsAdded   uint64
	itemsUpdated uint64
	addedItemIDs map[inboxItemIdentifier]struct{}
}

// Update replays staged immutable InboxDropBatch drops from
// <stateRoot>/inbox/imports/ into inbox.db (moving newly processed drops to
// imports/applied/), preserves original files immutably under originals/, and
// runs local extraction on newly ingested and pending_extractor items.
func (*App) Update(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	archiveDir := inboxArchiveDirectoryForRequest(req)
	importsDirectory := filepath.Join(archiveDir, "imports")
	if err := os.MkdirAll(filepath.Join(importsDirectory, "applied"), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(inboxOriginalsDirectoryForArchiveDir(archiveDir), 0o700); err != nil {
		return nil, err
	}

	batchDrops, failures, err := readPendingInboxBatchDrops(ctx, db, importsDirectory)
	if err != nil {
		return nil, err
	}

	stats := inboxArchiveUpdateStatistics{
		addedItemIDs: make(map[inboxItemIdentifier]struct{}),
	}
	for _, pending := range batchDrops {
		batchStats, applyErr := applyInboxDropBatch(ctx, db, archiveDir, pending.name, pending.batch)
		if applyErr != nil {
			failures = append(failures, fmt.Errorf("apply inbox import %s: %w", pending.name, applyErr))
			continue
		}
		stats.itemsAdded += batchStats.itemsAdded
		stats.itemsUpdated += batchStats.itemsUpdated
		for id := range batchStats.addedItemIDs {
			stats.addedItemIDs[id] = struct{}{}
		}
		if pending.retained {
			continue
		}
		if renameErr := os.Rename(pending.directoryPath, filepath.Join(importsDirectory, "applied", pending.name)); renameErr != nil {
			failures = append(failures, renameErr)
		}
	}

	// Extraction may run external tools. Commit every batch before starting it.
	reextractStats, reextractErr := reextractInboxItems(ctx, db, archiveDir, "", false, true, stats.addedItemIDs)
	if reextractErr != nil {
		failures = append(failures, reextractErr)
	}
	stats.itemsUpdated += reextractStats.previouslyArchivedItemsChanged

	return &update.TrawlerArchiveUpdateReport{
		ArchiveRecordCountAddedByThisUpdate:   proto.Uint64(stats.itemsAdded),
		ArchiveRecordCountUpdatedByThisUpdate: proto.Uint64(stats.itemsUpdated),
		ArchiveRecordCountRemovedByThisUpdate: proto.Uint64(0),
	}, errors.Join(failures...)
}

func readPendingInboxBatchDrops(
	ctx context.Context,
	db *sql.DB,
	importsDirectory string,
) ([]pendingInboxBatchDrop, []error, error) {
	var batches []pendingInboxBatchDrop
	var failures []error

	applied, err := trawlkit.ReadAppliedArchiveImportNames(db.QueryContext(ctx, "SELECT name FROM inbox_imports"))
	if err != nil {
		return nil, nil, err
	}
	for _, base := range []string{importsDirectory, filepath.Join(importsDirectory, "applied")} {
		entries, err := os.ReadDir(base)
		if err != nil {
			return nil, nil, err
		}
		retained := base != importsDirectory
		for _, entry := range entries {
			name := entry.Name()
			if name == "applied" || strings.HasPrefix(name, ".") || (retained && applied[name]) {
				continue
			}
			fullPath := filepath.Join(base, name)
			if entry.IsDir() {
				batchFile := filepath.Join(fullPath, inboxImportBinaryProtobufFileName)
				if _, statErr := os.Stat(batchFile); errors.Is(statErr, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, inboxImportPrototextFileName)
				}
				if _, statErr := os.Stat(batchFile); errors.Is(statErr, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, inboxImportJSONFileName)
				}
				batch, decErr := decodeInboxDropBatchFile(batchFile)
				if decErr != nil {
					failures = append(failures, fmt.Errorf("read inbox import %s: %w", name, decErr))
					continue
				}
				batches = append(batches, pendingInboxBatchDrop{
					name:          name,
					directoryPath: fullPath,
					retained:      retained,
					batch:         batch,
				})
				continue
			}

			switch strings.ToLower(filepath.Ext(name)) {
			case ".pb", ".txtpb", ".json":
				batch, decErr := decodeInboxDropBatchFile(fullPath)
				if decErr != nil {
					failures = append(failures, fmt.Errorf("read inbox import %s: %w", name, decErr))
					continue
				}
				batches = append(batches, pendingInboxBatchDrop{
					name:          name,
					directoryPath: fullPath,
					retained:      retained,
					batch:         batch,
				})
			}
		}
	}

	sort.Slice(batches, func(i, j int) bool {
		lhs, rhs := batches[i].batch.GetLogPosition(), batches[j].batch.GetLogPosition()
		if lhs != nil || rhs != nil {
			return mobilelog.Before(lhs, rhs)
		}
		left, right := batches[i].batch.GetExportedAt().AsTime(), batches[j].batch.GetExportedAt().AsTime()
		if left.Equal(right) {
			return batches[i].name < batches[j].name
		}
		return left.Before(right)
	})
	return batches, failures, nil
}

func applyInboxDropBatch(
	ctx context.Context,
	db *sql.DB,
	archiveDir string,
	batchName string,
	batch *contract.InboxDropBatch,
) (inboxArchiveUpdateStatistics, error) {
	stats := inboxArchiveUpdateStatistics{
		addedItemIDs: make(map[inboxItemIdentifier]struct{}, len(batch.GetItems())),
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer func() { _ = tx.Rollback() }()
	alreadyApplied, err := inboxImportWasApplied(ctx, tx, batchName)
	if err != nil || alreadyApplied {
		return stats, err
	}
	if err := mobilelog.Advance(ctx, tx, batch.GetLogPosition()); err != nil {
		return stats, err
	}

	defaultDroppedAt := batch.GetExportedAt().AsTime().UTC()
	defaultDeviceName := strings.TrimSpace(batch.GetDeviceName())

	for _, item := range batch.GetItems() {
		stored, added, ingestErr := ingestInboxDropItem(ctx, tx, archiveDir, item, defaultDeviceName, defaultDroppedAt, batchName)
		if ingestErr != nil {
			return stats, ingestErr
		}
		if added {
			stats.addedItemIDs[stored.itemIdentifier] = struct{}{}
			stats.itemsAdded++
		}
	}

	if err := recordAppliedInboxImport(ctx, tx, batchName, "inbox_drop_batch", batchName, stats.itemsAdded, stats.itemsUpdated); err != nil {
		return stats, err
	}
	return stats, tx.Commit()
}

func ingestInboxDropItem(
	ctx context.Context,
	tx *sql.Tx,
	archiveDir string,
	item *contract.InboxDropItem,
	defaultDeviceName string,
	defaultDroppedAt time.Time,
	importOrigin string,
) (storedInboxItemRecord, bool, error) {
	if err := validateInboxDropItem(item); err != nil {
		return storedInboxItemRecord{}, false, err
	}

	contentBytes := item.GetContentBytes()
	payloadSHA := strings.ToLower(strings.TrimSpace(item.GetContentSha256Hex()))
	if len(contentBytes) > 0 {
		sum := sha256.Sum256(contentBytes)
		payloadSHA = hex.EncodeToString(sum[:])
	}

	clientItemID := strings.TrimSpace(item.GetClientItemIdentifier())
	itemID := deriveInboxItemIdentifier(item, payloadSHA)
	existing, found, err := readStoredInboxItemByIdentifier(ctx, tx, itemID)
	if err != nil {
		return storedInboxItemRecord{}, false, err
	}
	if found {
		if existing.contentSHA256Hex != payloadSHA ||
			existing.plainText != strings.TrimSpace(item.GetPlainText()) ||
			existing.sourceURL != strings.TrimSpace(item.GetSourceUrl()) ||
			existing.userNote != strings.TrimSpace(item.GetUserNote()) ||
			existing.title != strings.TrimSpace(item.GetTitle()) {
			return storedInboxItemRecord{}, false, errors.New("inbox item identifier reused for different content")
		}
		return existing, false, nil
	}

	droppedAt := defaultDroppedAt
	if item.GetDroppedAt() != nil {
		droppedAt = item.GetDroppedAt().AsTime().UTC()
	}
	if droppedAt.IsZero() {
		droppedAt = time.Now().UTC()
	}
	nowUnix := time.Now().UTC().Unix()

	sourceDevice := strings.TrimSpace(item.GetSourceDeviceName())
	if sourceDevice == "" {
		sourceDevice = defaultDeviceName
	}
	sourceApp := strings.TrimSpace(item.GetSourceApplicationName())
	originalFilename := strings.TrimSpace(item.GetOriginalFilename())
	mimeType := normalizedInboxMIMEType(item.GetMimeType())
	if mimeType == "" {
		mimeType = detectInboxItemMIMEType(originalFilename, contentBytes)
	}

	var storedRelativePath string
	if len(contentBytes) > 0 {
		relPath, storeErr := writeImmutableInboxOriginalFile(archiveDir, itemID, originalFilename, mimeType, contentBytes)
		if storeErr != nil {
			return storedInboxItemRecord{}, false, storeErr
		}
		storedRelativePath = relPath
		if originalFilename == "" {
			originalFilename = filepath.Base(relPath)
		}
	}

	record := storedInboxItemRecord{
		itemIdentifier:             itemID,
		canonicalReference:         canonicalReferenceForInboxItem(itemID),
		clientItemIdentifier:       clientItemID,
		droppedAtUnix:              droppedAt.Unix(),
		sourceDeviceName:           sourceDevice,
		sourceApplicationName:      sourceApp,
		title:                      strings.TrimSpace(item.GetTitle()),
		userNote:                   strings.TrimSpace(item.GetUserNote()),
		originalFilename:           originalFilename,
		storedOriginalRelativePath: storedRelativePath,
		mimeType:                   mimeType,
		sourceURL:                  strings.TrimSpace(item.GetSourceUrl()),
		plainText:                  strings.TrimSpace(item.GetPlainText()),
		contentByteCount:           int64(len(contentBytes)),
		contentSHA256Hex:           payloadSHA,
		tags:                       normalizeInboxTags(item.GetTags()),
		importOrigin:               importOrigin,
		createdAtUnix:              nowUnix,
		updatedAtUnix:              nowUnix,
		extraction:                 storedInboxItemExtraction{extractionStatus: inboxExtractionStatusPendingExtractor},
		triage:                     storedInboxItemTriage{triageStatus: inboxTriageStatusUnfiled},
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO inbox_items(
			item_identifier, canonical_reference, client_item_identifier,
			dropped_at_unix, source_device_name, source_application_name,
			title, user_note, original_filename, stored_original_relative_path,
			mime_type, source_url, plain_text, content_byte_count, content_sha256_hex,
			tags_json, import_origin, created_at_unix, updated_at_unix
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		string(record.itemIdentifier),
		record.canonicalReference,
		record.clientItemIdentifier,
		record.droppedAtUnix,
		record.sourceDeviceName,
		record.sourceApplicationName,
		record.title,
		record.userNote,
		record.originalFilename,
		record.storedOriginalRelativePath,
		record.mimeType,
		record.sourceURL,
		record.plainText,
		record.contentByteCount,
		record.contentSHA256Hex,
		encodeInboxTagsJSON(record.tags),
		record.importOrigin,
		record.createdAtUnix,
		record.updatedAtUnix,
	); err != nil {
		return storedInboxItemRecord{}, false, err
	}

	if err := upsertInboxItemExtractionRecord(ctx, tx, record.itemIdentifier, record.extraction); err != nil {
		return storedInboxItemRecord{}, false, err
	}
	if err := upsertInboxItemTriageRecord(ctx, tx, record.itemIdentifier, record.triage); err != nil {
		return storedInboxItemRecord{}, false, err
	}
	if err := rebuildInboxItemSearchEntry(ctx, tx, record); err != nil {
		return storedInboxItemRecord{}, false, err
	}
	return record, true, nil
}

func deriveInboxItemIdentifier(item *contract.InboxDropItem, payloadSHA string) inboxItemIdentifier {
	if clientID := strings.TrimSpace(item.GetClientItemIdentifier()); clientID != "" {
		lower := strings.ToLower(clientID)
		if safeInboxClientIdentifierPattern.MatchString(lower) && !strings.EqualFold(lower, "applied") {
			return inboxItemIdentifier(lower)
		}
		return inboxItemIdentifier(deterministicInboxDigestHex("client", clientID))
	}
	return inboxItemIdentifier(deterministicInboxDigestHex(
		"content",
		payloadSHA,
		strings.TrimSpace(item.GetPlainText()),
		strings.TrimSpace(item.GetUserNote()),
		strings.TrimSpace(item.GetSourceUrl()),
		strings.TrimSpace(item.GetOriginalFilename()),
		strings.TrimSpace(item.GetTitle()),
	))
}

func detectInboxItemMIMEType(originalFilename string, contentBytes []byte) string {
	if ext := strings.ToLower(filepath.Ext(strings.TrimSpace(originalFilename))); ext != "" {
		if byExt := normalizedInboxMIMEType(mime.TypeByExtension(ext)); byExt != "" {
			return byExt
		}
		switch ext {
		case ".md", ".markdown":
			return "text/markdown"
		case ".heic":
			return "image/heic"
		case ".heif":
			return "image/heif"
		case ".m4a":
			return "audio/mp4"
		case ".opus":
			return "audio/opus"
		case ".flac":
			return "audio/flac"
		case ".docx":
			return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
		case ".xlsx":
			return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
		case ".pptx":
			return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
		}
	}
	if len(contentBytes) > 0 {
		return normalizedInboxMIMEType(http.DetectContentType(contentBytes))
	}
	return ""
}

// writeImmutableInboxOriginalFile writes dropped bytes to
// <archiveDir>/originals/<item_id>/<safe_filename> with mode 0600, preventing
// path traversal and never overwriting an already-archived original file.
func writeImmutableInboxOriginalFile(
	archiveDir string,
	itemID inboxItemIdentifier,
	originalFilename string,
	mimeType string,
	contentBytes []byte,
) (string, error) {
	itemIDText := string(itemID)
	if !safeInboxClientIdentifierPattern.MatchString(itemIDText) {
		return "", fmt.Errorf("unsafe inbox item identifier %q", itemIDText)
	}
	safeFilename := sanitizeOriginalFilename(originalFilename, mimeType)

	originalsRoot := filepath.Clean(inboxOriginalsDirectoryForArchiveDir(archiveDir))
	itemDir := filepath.Join(originalsRoot, itemIDText)
	if !strings.HasPrefix(itemDir, originalsRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("resolved originals directory escaped root for %q", itemIDText)
	}
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return "", err
	}

	targetPath := filepath.Join(itemDir, safeFilename)
	if filepath.Dir(targetPath) != itemDir || !strings.HasPrefix(targetPath, itemDir+string(os.PathSeparator)) {
		return "", fmt.Errorf("resolved original file path escaped item directory for %q", safeFilename)
	}
	relPath := filepath.Join("originals", itemIDText, safeFilename)

	// A crash can leave a complete file before the archive transaction commits.
	if original, err := os.ReadFile(targetPath); err == nil {
		if !bytes.Equal(original, contentBytes) {
			return "", errors.New("archived inbox original differs from pending item")
		}
		return relPath, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	file, err := os.CreateTemp(itemDir, ".writing-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err := file.Write(contentBytes); err != nil {
		_ = file.Close()
		return "", err
	}
	syncErr := file.Sync()
	if err := errors.Join(syncErr, file.Close()); err != nil {
		return "", err
	}
	if err := os.Link(file.Name(), targetPath); err != nil {
		return "", err
	}
	return relPath, nil
}

// sanitizeOriginalFilename strips directory paths, control characters, path
// traversal segments, and leading dots so the stored filename is always a safe
// single basename under originals/<item_id>/.
func sanitizeOriginalFilename(rawFilename, mimeType string) string {
	// Normalize Windows and POSIX path separators before extracting basename.
	replaced := strings.ReplaceAll(strings.TrimSpace(rawFilename), "\\", "/")
	if idx := strings.LastIndex(replaced, "/"); idx >= 0 {
		replaced = replaced[idx+1:]
	}

	var b strings.Builder
	for _, r := range replaced {
		switch {
		case r == 0 || unicode.IsControl(r):
			continue
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	cleaned := strings.TrimSpace(b.String())
	cleaned = strings.TrimLeft(cleaned, ".")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = "item" + defaultExtensionForMIMEType(mimeType)
	}

	if len(cleaned) > maxSafeOriginalFilenameBytes {
		ext := filepath.Ext(cleaned)
		if len(ext) > 16 {
			ext = ""
		}
		stem := strings.TrimSuffix(cleaned, ext)
		maxStem := max(maxSafeOriginalFilenameBytes-len(ext), 1)
		cleaned = truncateUTF8StringToByteLimit(stem, maxStem) + ext
	}
	return cleaned
}

func defaultExtensionForMIMEType(mimeType string) string {
	switch normalizedInboxMIMEType(mimeType) {
	case "application/pdf":
		return ".pdf"
	case "text/plain":
		return ".txt"
	case "text/markdown":
		return ".md"
	case "application/json":
		return ".json"
	case "text/csv":
		return ".csv"
	case "application/xml", "text/xml":
		return ".xml"
	case "text/html":
		return ".html"
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/heic":
		return ".heic"
	case "image/webp":
		return ".webp"
	case "audio/mp4", "audio/x-m4a":
		return ".m4a"
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav", "audio/x-wav":
		return ".wav"
	default:
		return ".bin"
	}
}

func resolvedOriginalFilePath(archiveDir string, item storedInboxItemRecord) string {
	if strings.TrimSpace(item.storedOriginalRelativePath) == "" {
		return ""
	}
	return filepath.Join(archiveDir, item.storedOriginalRelativePath)
}

type inboxContentReextractionStatistics struct {
	previouslyArchivedItemsChanged uint64
	itemsEvaluated                 uint64
	itemsExtracted                 uint64
	itemsStillPending              uint64
	itemsFailed                    uint64
	itemsNotNeeded                 uint64
	singleItem                     *storedInboxItemRecord
	singleItemTargeted             bool
}

func inboxItemExtractionChanged(previous storedInboxItemExtraction, next inboxItemContentExtractionResult) bool {
	if previous.extractedAtUnix == 0 {
		return true
	}
	return previous.extractionStatus != next.status ||
		previous.extractedText != next.extractedText ||
		previous.extractorName != next.extractorName ||
		previous.extractorVersion != next.extractorVersion ||
		previous.extractionError != next.extractionError
}

func runReextractionForSingleItem(
	ctx context.Context,
	db *sql.DB,
	archiveDir string,
	item storedInboxItemRecord,
) (storedInboxItemRecord, bool, error) {
	originalAbsPath := resolvedOriginalFilePath(archiveDir, item)
	res := extractInboxItemContent(
		ctx,
		originalAbsPath,
		item.mimeType,
		item.originalFilename,
		item.plainText,
		item.sourceURL,
	)
	if !inboxItemExtractionChanged(item.extraction, res) {
		return item, false, nil
	}

	nowUnix := time.Now().UTC().Unix()
	item.extraction = storedInboxItemExtraction{
		extractedText:    res.extractedText,
		extractorName:    res.extractorName,
		extractorVersion: res.extractorVersion,
		extractedAtUnix:  nowUnix,
		extractionStatus: res.status,
		extractionError:  res.extractionError,
	}
	item.updatedAtUnix = nowUnix

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return item, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := upsertInboxItemExtractionRecord(ctx, tx, item.itemIdentifier, item.extraction); err != nil {
		return item, false, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE inbox_items SET updated_at_unix = ? WHERE item_identifier = ?", nowUnix, string(item.itemIdentifier)); err != nil {
		return item, false, err
	}
	if err := rebuildInboxItemSearchEntry(ctx, tx, item); err != nil {
		return item, false, err
	}
	if err := tx.Commit(); err != nil {
		return item, false, err
	}
	return item, true, nil
}

func reextractInboxItems(
	ctx context.Context,
	db *sql.DB,
	archiveDir string,
	targetItemID inboxItemIdentifier,
	includeAll bool,
	pendingOnly bool,
	addedItemIDs map[inboxItemIdentifier]struct{},
) (inboxContentReextractionStatistics, error) {
	var stats inboxContentReextractionStatistics
	var (
		items []storedInboxItemRecord
		err   error
	)
	switch {
	case targetItemID != "":
		stats.singleItemTargeted = true
		item, found, readErr := readStoredInboxItemByIdentifier(ctx, db, targetItemID)
		if readErr != nil {
			return stats, readErr
		}
		if !found {
			return stats, fmt.Errorf("inbox item %q not found", targetItemID)
		}
		items = []storedInboxItemRecord{item}
	case includeAll:
		items, err = readStoredInboxItemRecords(ctx, db, "ORDER BY i.dropped_at_unix DESC")
	case pendingOnly:
		items, err = readStoredInboxItemRecords(ctx, db, "WHERE e.extraction_status = ? ORDER BY i.dropped_at_unix DESC", string(inboxExtractionStatusPendingExtractor))
	default:
		items, err = readStoredInboxItemRecords(ctx, db, "WHERE COALESCE(e.extraction_status, 'pending_extractor') IN (?, ?) ORDER BY i.dropped_at_unix DESC",
			string(inboxExtractionStatusPendingExtractor), string(inboxExtractionStatusFailed))
	}
	if err != nil {
		return stats, err
	}

	for _, item := range items {
		updated, changed, runErr := runReextractionForSingleItem(ctx, db, archiveDir, item)
		if runErr != nil {
			return stats, runErr
		}
		if _, added := addedItemIDs[item.itemIdentifier]; !added && changed {
			stats.previouslyArchivedItemsChanged++
		}
		stats.itemsEvaluated++
		switch updated.extraction.extractionStatus {
		case inboxExtractionStatusExtracted:
			stats.itemsExtracted++
		case inboxExtractionStatusPendingExtractor:
			stats.itemsStillPending++
		case inboxExtractionStatusFailed:
			stats.itemsFailed++
		case inboxExtractionStatusNotNeeded:
			stats.itemsNotNeeded++
		default:
			stats.itemsFailed++
		}
		if stats.singleItemTargeted {
			copied := updated
			stats.singleItem = &copied
		}
	}
	return stats, nil
}

func buildInboxDropItemFromCLIAdd(
	filePath string,
	title string,
	userNote string,
	sourceApplication string,
	sourceURL string,
	plainText string,
) (*contract.InboxDropItem, string, error) {
	hostname, _ := os.Hostname()
	if strings.TrimSpace(hostname) == "" {
		hostname = "local-mac"
	}
	sourceApp := strings.TrimSpace(sourceApplication)
	if sourceApp == "" {
		sourceApp = "cli"
	}

	item := &contract.InboxDropItem{
		DroppedAt:             timestamppb.Now(),
		SourceDeviceName:      hostname,
		SourceApplicationName: sourceApp,
		Title:                 strings.TrimSpace(title),
		UserNote:              strings.TrimSpace(userNote),
		SourceUrl:             strings.TrimSpace(sourceURL),
		PlainText:             strings.TrimSpace(plainText),
	}

	trimmedPath := strings.TrimSpace(filePath)
	if trimmedPath != "" {
		absPath, err := filepath.Abs(trimmedPath)
		if err != nil {
			return nil, hostname, err
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return nil, hostname, fmt.Errorf("cannot read %s: %w", trimmedPath, err)
		}
		if info.IsDir() {
			return nil, hostname, fmt.Errorf("path %q is a directory; pass a single file", trimmedPath)
		}
		if info.Size() > MaxInboxItemContentBytes {
			return nil, hostname, fmt.Errorf("file %s (%d bytes) exceeds %d byte limit", filepath.Base(absPath), info.Size(), MaxInboxItemContentBytes)
		}
		contentBytes, err := os.ReadFile(absPath)
		if err != nil {
			return nil, hostname, fmt.Errorf("read %s: %w", trimmedPath, err)
		}
		sum := sha256.Sum256(contentBytes)
		item.OriginalFilename = filepath.Base(absPath)
		item.ContentBytes = contentBytes
		item.ContentSha256Hex = hex.EncodeToString(sum[:])
		item.MimeType = detectInboxItemMIMEType(item.OriginalFilename, contentBytes)
	}

	if err := validateInboxDropItem(item); err != nil {
		return nil, hostname, errors.New("provide a file PATH or at least one of --text, --url, or --note")
	}
	return item, hostname, nil
}
