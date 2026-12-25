package inbox

import (
	"context"
	"crypto/rand"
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

// StageInboxDropBatchBinaryImport validates batch and writes it atomically as
// one immutable binary protobuf import directory under importsDirectory. When a
// client retries with the same client_batch_identifier (or exact same payload),
// an already-staged or already-applied batch is reported as a duplicate without
// rewriting disk state.
func StageInboxDropBatchBinaryImport(
	importsDirectory string,
	batch *contract.InboxDropBatch,
) (batchIdentifier string, duplicate bool, err error) {
	if err := validateInboxDropBatch(batch); err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrInvalidInboxBatch, err)
	}
	clientID := strings.TrimSpace(batch.GetClientBatchIdentifier())
	if clientID != "" {
		if !safeInboxClientIdentifierPattern.MatchString(clientID) || strings.EqualFold(clientID, "applied") {
			return "", false, fmt.Errorf("%w: client_batch_identifier must use letters, digits, dots, underscores, or hyphens (max 80 chars, not \"applied\")", ErrInvalidInboxBatch)
		}
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(batch)
	if err != nil {
		return "", false, err
	}
	if len(encoded) > MaxInboxBatchPayloadBytes {
		return "", false, fmt.Errorf("%w: batch payload %d bytes exceeds %d byte limit", ErrInvalidInboxBatch, len(encoded), MaxInboxBatchPayloadBytes)
	}
	if err := os.MkdirAll(importsDirectory, 0o700); err != nil {
		return "", false, err
	}
	if clientID != "" {
		batchIdentifier = clientID
	} else {
		digest := sha256.Sum256(encoded)
		batchIdentifier = batch.GetExportedAt().AsTime().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(digest[:6])
	}

	finalDirectory := filepath.Join(importsDirectory, batchIdentifier)
	appliedDirectory := filepath.Join(importsDirectory, "applied", batchIdentifier)
	if _, statErr := os.Stat(finalDirectory); statErr == nil {
		return batchIdentifier, true, nil
	}
	if _, statErr := os.Stat(appliedDirectory); statErr == nil {
		return batchIdentifier, true, nil
	}

	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", false, err
	}
	staging := filepath.Join(importsDirectory, ".incoming-"+batchIdentifier+"-"+hex.EncodeToString(suffix))
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", false, err
	}
	if err := os.WriteFile(filepath.Join(staging, inboxImportBinaryProtobufFileName), encoded, 0o600); err != nil {
		_ = os.RemoveAll(staging)
		return "", false, err
	}
	if err := os.Rename(staging, finalDirectory); err != nil {
		_ = os.RemoveAll(staging)
		if _, statErr := os.Stat(finalDirectory); statErr == nil {
			return batchIdentifier, true, nil
		}
		return "", false, err
	}
	return batchIdentifier, false, nil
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
	itemsAdded       uint64
	itemsUpdated     uint64
	processedItemIDs map[inboxItemIdentifier]struct{}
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
		processedItemIDs: make(map[inboxItemIdentifier]struct{}),
	}
	for _, pending := range batchDrops {
		batchStats, applyErr := applyInboxDropBatch(ctx, db, archiveDir, pending.name, pending.batch)
		if applyErr != nil {
			failures = append(failures, fmt.Errorf("apply inbox import %s: %w", pending.name, applyErr))
			continue
		}
		stats.itemsAdded += batchStats.itemsAdded
		stats.itemsUpdated += batchStats.itemsUpdated
		for id := range batchStats.processedItemIDs {
			stats.processedItemIDs[id] = struct{}{}
		}
		if pending.retained {
			continue
		}
		if renameErr := os.Rename(pending.directoryPath, filepath.Join(importsDirectory, "applied", pending.name)); renameErr != nil {
			failures = append(failures, renameErr)
		}
	}

	// Retry extraction for previously archived items still waiting on an extractor.
	reextractStats, reextractErr := reextractInboxItems(ctx, db, archiveDir, "", false, true, stats.processedItemIDs)
	if reextractErr != nil {
		failures = append(failures, reextractErr)
	}
	stats.itemsUpdated += reextractStats.itemsExtracted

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

	for _, base := range []string{importsDirectory, filepath.Join(importsDirectory, "applied")} {
		entries, err := os.ReadDir(base)
		if err != nil {
			return nil, nil, err
		}
		retained := base != importsDirectory
		for _, entry := range entries {
			name := entry.Name()
			if name == "applied" || strings.HasPrefix(name, ".") {
				continue
			}
			fullPath := filepath.Join(base, name)
			if entry.IsDir() {
				if retained {
					applied, err := inboxImportWasApplied(ctx, db, name)
					if err != nil {
						return nil, nil, err
					}
					if applied {
						continue
					}
				}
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
				if retained {
					applied, err := inboxImportWasApplied(ctx, db, name)
					if err != nil {
						return nil, nil, err
					}
					if applied {
						continue
					}
				}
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
		processedItemIDs: make(map[inboxItemIdentifier]struct{}, len(batch.GetItems())),
	}
	alreadyApplied, err := inboxImportWasApplied(ctx, db, batchName)
	if err != nil || alreadyApplied {
		return stats, err
	}

	defaultDroppedAt := batch.GetExportedAt().AsTime().UTC()
	defaultDeviceName := strings.TrimSpace(batch.GetDeviceName())

	for _, item := range batch.GetItems() {
		stored, added, updated, ingestErr := ingestInboxDropItem(ctx, db, archiveDir, item, defaultDeviceName, defaultDroppedAt, batchName)
		if ingestErr != nil {
			return stats, ingestErr
		}
		stats.processedItemIDs[stored.itemIdentifier] = struct{}{}
		if added {
			stats.itemsAdded++
		} else if updated {
			stats.itemsUpdated++
		}
	}

	if err := recordAppliedInboxImport(ctx, db, batchName, "inbox_drop_batch", batchName, stats.itemsAdded, stats.itemsUpdated); err != nil {
		return stats, err
	}
	return stats, nil
}

func ingestInboxDropItem(
	ctx context.Context,
	db *sql.DB,
	archiveDir string,
	item *contract.InboxDropItem,
	defaultDeviceName string,
	defaultDroppedAt time.Time,
	importOrigin string,
) (storedInboxItemRecord, bool, bool, error) {
	if err := validateInboxDropItem(item); err != nil {
		return storedInboxItemRecord{}, false, false, err
	}

	contentBytes := item.GetContentBytes()
	payloadSHA := strings.ToLower(strings.TrimSpace(item.GetContentSha256Hex()))
	if len(contentBytes) > 0 {
		sum := sha256.Sum256(contentBytes)
		payloadSHA = hex.EncodeToString(sum[:])
	}

	clientItemID := strings.TrimSpace(item.GetClientItemIdentifier())
	if clientItemID != "" {
		existing, found, err := readStoredInboxItemByClientIdentifier(ctx, db, clientItemID)
		if err != nil {
			return storedInboxItemRecord{}, false, false, err
		}
		if found {
			updated, refreshed, refreshErr := maybeRetryPendingExtractionForExistingItem(ctx, db, archiveDir, existing)
			return refreshed, false, updated, refreshErr
		}
	}

	itemID := deriveInboxItemIdentifier(item, payloadSHA)
	existing, found, err := readStoredInboxItemByIdentifier(ctx, db, itemID)
	if err != nil {
		return storedInboxItemRecord{}, false, false, err
	}
	if found {
		updated, refreshed, refreshErr := maybeRetryPendingExtractionForExistingItem(ctx, db, archiveDir, existing)
		return refreshed, false, updated, refreshErr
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

	var (
		storedRelativePath string
		storedAbsolutePath string
	)
	if len(contentBytes) > 0 {
		relPath, absPath, storeErr := writeImmutableInboxOriginalFile(archiveDir, itemID, originalFilename, mimeType, contentBytes)
		if storeErr != nil {
			return storedInboxItemRecord{}, false, false, storeErr
		}
		storedRelativePath = relPath
		storedAbsolutePath = absPath
		if originalFilename == "" {
			originalFilename = filepath.Base(relPath)
		}
	}

	extractionRes := extractInboxItemContent(
		ctx,
		storedAbsolutePath,
		mimeType,
		originalFilename,
		item.GetPlainText(),
		item.GetSourceUrl(),
	)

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
		extraction: storedInboxItemExtraction{
			extractedText:    extractionRes.extractedText,
			extractorName:    extractionRes.extractorName,
			extractorVersion: extractionRes.extractorVersion,
			extractedAtUnix:  nowUnix,
			extractionStatus: extractionRes.status,
			extractionError:  extractionRes.extractionError,
		},
		triage: storedInboxItemTriage{
			triageStatus:  inboxTriageStatusUnfiled,
			triageNote:    "",
			triagedAtUnix: 0,
		},
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return storedInboxItemRecord{}, false, false, err
	}
	defer func() { _ = tx.Rollback() }()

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
		return storedInboxItemRecord{}, false, false, err
	}

	if err := upsertInboxItemExtractionRecord(ctx, tx, record.itemIdentifier, record.extraction); err != nil {
		return storedInboxItemRecord{}, false, false, err
	}
	if err := upsertInboxItemTriageRecord(ctx, tx, record.itemIdentifier, record.triage); err != nil {
		return storedInboxItemRecord{}, false, false, err
	}
	if err := rebuildInboxItemSearchEntry(ctx, tx, record); err != nil {
		return storedInboxItemRecord{}, false, false, err
	}
	if err := tx.Commit(); err != nil {
		return storedInboxItemRecord{}, false, false, err
	}
	return record, true, false, nil
}

func maybeRetryPendingExtractionForExistingItem(
	ctx context.Context,
	db *sql.DB,
	archiveDir string,
	existing storedInboxItemRecord,
) (bool, storedInboxItemRecord, error) {
	if existing.extraction.extractionStatus != inboxExtractionStatusPendingExtractor {
		return false, existing, nil
	}
	updated, changed, err := runReextractionForSingleItem(ctx, db, archiveDir, existing)
	if err != nil {
		return false, existing, err
	}
	return changed, updated, nil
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
) (relativePath string, absolutePath string, err error) {
	itemIDText := string(itemID)
	if !safeInboxClientIdentifierPattern.MatchString(itemIDText) {
		return "", "", fmt.Errorf("unsafe inbox item identifier %q", itemIDText)
	}
	safeFilename := sanitizeOriginalFilename(originalFilename, mimeType)

	originalsRoot := filepath.Clean(inboxOriginalsDirectoryForArchiveDir(archiveDir))
	itemDir := filepath.Join(originalsRoot, itemIDText)
	if !strings.HasPrefix(itemDir, originalsRoot+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("resolved originals directory escaped root for %q", itemIDText)
	}
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return "", "", err
	}

	targetPath := filepath.Join(itemDir, safeFilename)
	if filepath.Dir(targetPath) != itemDir || !strings.HasPrefix(targetPath, itemDir+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("resolved original file path escaped item directory for %q", safeFilename)
	}
	relPath := filepath.Join("originals", itemIDText, safeFilename)

	// Originals are immutable: if already written, never overwrite.
	if info, statErr := os.Stat(targetPath); statErr == nil && !info.IsDir() {
		return relPath, targetPath, nil
	}

	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", "", err
	}
	tempPath := filepath.Join(itemDir, ".writing-"+hex.EncodeToString(suffix))
	if err := os.WriteFile(tempPath, contentBytes, 0o600); err != nil {
		_ = os.Remove(tempPath)
		return "", "", err
	}
	if err := os.Rename(tempPath, targetPath); err != nil {
		_ = os.Remove(tempPath)
		return "", "", err
	}
	return relPath, targetPath, nil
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
	itemsEvaluated     uint64
	itemsExtracted     uint64
	itemsStillPending  uint64
	itemsFailed        uint64
	itemsNotNeeded     uint64
	singleItem         *storedInboxItemRecord
	singleItemTargeted bool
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
	skipItemIDs map[inboxItemIdentifier]struct{},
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
		items, err = readStoredInboxItemRecords(ctx, db, "WHERE COALESCE(e.extraction_status, 'pending_extractor') = ? ORDER BY i.dropped_at_unix DESC", string(inboxExtractionStatusPendingExtractor))
	default:
		items, err = readStoredInboxItemRecords(ctx, db, "WHERE COALESCE(e.extraction_status, 'pending_extractor') IN (?, ?) ORDER BY i.dropped_at_unix DESC",
			string(inboxExtractionStatusPendingExtractor), string(inboxExtractionStatusFailed))
	}
	if err != nil {
		return stats, err
	}

	for _, item := range items {
		if _, skip := skipItemIDs[item.itemIdentifier]; skip {
			continue
		}
		updated, _, runErr := runReextractionForSingleItem(ctx, db, archiveDir, item)
		if runErr != nil {
			return stats, runErr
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
