package reminders

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	contract "github.com/opentrawl/opentrawl/trawlers/reminders/proto/trawl/reminders"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/mobilelog"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

// RemindersImportsDirectoryForStateRoot is where iOS devices or callers drop
// immutable RemindersExportBatch payloads for replay during Update.
func RemindersImportsDirectoryForStateRoot(stateRoot string) string {
	return filepath.Join(stateRoot, "reminders", "imports")
}

var (
	// ErrInvalidRemindersBatch marks caller-supplied batch validation failures
	// so HTTP endpoints can separate 400 client errors from 500 storage errors.
	ErrInvalidRemindersBatch = errors.New("invalid reminders ingest batch")
)

func StageRemindersExportBatchBinaryImport(
	importsDirectory string,
	batch *contract.RemindersExportBatch,
) (batchIdentifier string, duplicate bool, err error) {
	if err := validateRemindersExportBatch(batch); err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrInvalidRemindersBatch, err)
	}
	if batch.GetLogPosition().GetHistorical() {
		return "", false, mobilelog.ErrInvalidPosition
	}
	return mobilelog.Append(importsDirectory, batch)
}

func validateRemindersExportBatch(batch *contract.RemindersExportBatch) error {
	if batch == nil {
		return errors.New("reminders export batch is empty")
	}
	if batch.GetExportedAt() == nil || batch.GetExportedAt().CheckValid() != nil {
		return errors.New("exported_at is required")
	}
	if strings.TrimSpace(batch.GetDeviceName()) == "" {
		return errors.New("device_name is required")
	}
	for index, list := range batch.GetLists() {
		if strings.TrimSpace(list.GetTitle()) == "" &&
			strings.TrimSpace(list.GetExternalIdentifier()) == "" &&
			strings.TrimSpace(list.GetCloudkitIdentifier()) == "" {
			return fmt.Errorf("lists[%d] needs title, external_identifier, or cloudkit_identifier", index)
		}
	}
	for index, item := range batch.GetReminders() {
		if strings.TrimSpace(item.GetTitle()) == "" && strings.TrimSpace(item.GetNotes()) == "" {
			return fmt.Errorf("reminders[%d] needs title or notes", index)
		}
	}
	return nil
}

func decodeRemindersExportBatchFile(filePath string) (*contract.RemindersExportBatch, error) {
	encoded, err := os.ReadFile(filePath) // #nosec G304 -- reads staged import file inside stateRoot/reminders/imports.
	if err != nil {
		return nil, err
	}
	batch := &contract.RemindersExportBatch{}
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
	if err := validateRemindersExportBatch(batch); err != nil {
		return nil, err
	}
	return batch, nil
}

type pendingRemindersBatchDrop struct {
	name          string
	directoryPath string
	retained      bool
	batch         *contract.RemindersExportBatch
}

// Update replays all staged iPhone EventKit batches from
// <stateRoot>/reminders/imports/ (moving newly applied drops to
// imports/applied/) and merges local macOS Reminders SQLite stores when
// present, deduplicating both sources into one canonical archive.
func (a *App) Update(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	importsDirectory := filepath.Join(filepath.Dir(req.TrawlerArchivePaths.TrawlerArchivePath), "imports")
	if err := os.MkdirAll(filepath.Join(importsDirectory, "applied"), 0o700); err != nil {
		return nil, err
	}

	if req.ReportTrawlerCommandProgress != nil {
		req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "imports", Message: "replaying staged Reminders batches"})
	}
	batchDrops, failures, err := readPendingRemindersDrops(ctx, db, importsDirectory)
	if err != nil {
		return nil, err
	}

	var totalStats remindersUpdateStatistics
	for _, pending := range batchDrops {
		batchStats, applyErr := applyRemindersExportBatch(ctx, db, pending.name, pending.batch)
		if applyErr != nil {
			failures = append(failures, fmt.Errorf("apply reminders import %s: %w", pending.name, applyErr))
			continue
		}
		totalStats.merge(batchStats)
		if pending.retained {
			continue
		}
		if err := os.Rename(pending.directoryPath, filepath.Join(importsDirectory, "applied", pending.name)); err != nil {
			failures = append(failures, err)
		}
	}

	if req.ReportTrawlerCommandProgress != nil {
		req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "source", Message: "reading local Mac Reminders stores"})
	}
	localSnapshot, localErr := readLocalMacRemindersStores(ctx, "")
	if localErr != nil {
		// If the user has staged or previously archived iOS batches and local
		// Mac Reminders access is denied, log the local permission gap rather
		// than failing iPhone-only sync.
		hasIOSImports, checkErr := hasAnyAppliedRemindersImport(ctx, db)
		if errors.Is(localErr, os.ErrPermission) && (len(batchDrops) > 0 || (checkErr == nil && hasIOSImports)) {
			if req.TrawlerCommandLog != nil {
				_ = req.TrawlerCommandLog.Info("mac_reminders_skipped_permission", "local Mac Reminders directory could not be read; continuing with iOS EventKit archive")
			}
		} else {
			failures = append(failures, fmt.Errorf("read local Mac Reminders: %w", localErr))
		}
	} else if localSnapshot.storeFound {
		macStats, macErr := applyLocalMacRemindersSnapshot(ctx, db, localSnapshot)
		if macErr != nil {
			failures = append(failures, fmt.Errorf("apply local Mac Reminders snapshot: %w", macErr))
		} else {
			totalStats.merge(macStats)
		}
	}

	if req.TrawlerCommandLog != nil {
		_ = req.TrawlerCommandLog.Info("update_done", strings.Join([]string{
			"lists_added=" + strconv.FormatUint(totalStats.listsAdded, 10),
			"lists_updated=" + strconv.FormatUint(totalStats.listsUpdated, 10),
			"reminders_added=" + strconv.FormatUint(totalStats.remindersAdded, 10),
			"reminders_updated=" + strconv.FormatUint(totalStats.remindersUpdated, 10),
			"reminders_removed=" + strconv.FormatUint(totalStats.remindersRemoved, 10),
		}, " "))
	}

	return &update.TrawlerArchiveUpdateReport{
		ArchiveRecordCountAddedByThisUpdate:   proto.Uint64(totalStats.remindersAdded),
		ArchiveRecordCountUpdatedByThisUpdate: proto.Uint64(totalStats.remindersUpdated),
		ArchiveRecordCountRemovedByThisUpdate: proto.Uint64(totalStats.remindersRemoved),
	}, errors.Join(failures...)
}

func hasAnyAppliedRemindersImport(ctx context.Context, db *sql.DB) (bool, error) {
	var count int64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM reminders_imports").Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func readPendingRemindersDrops(
	ctx context.Context,
	db *sql.DB,
	importsDirectory string,
) ([]pendingRemindersBatchDrop, []error, error) {
	var batches []pendingRemindersBatchDrop
	var failures []error

	applied, err := trawlkit.ReadAppliedArchiveImportNames(db.QueryContext(ctx, "SELECT batch_name FROM reminders_imports"))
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
				batchFile := filepath.Join(fullPath, reminderImportBinaryProtobufFileName)
				if _, statErr := os.Stat(batchFile); errors.Is(statErr, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, reminderImportPrototextFileName)
				}
				if _, statErr := os.Stat(batchFile); errors.Is(statErr, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, reminderImportJSONFileName)
				}
				batch, decErr := decodeRemindersExportBatchFile(batchFile)
				if decErr != nil {
					failures = append(failures, fmt.Errorf("read reminders import %s: %w", name, decErr))
					continue
				}
				batches = append(batches, pendingRemindersBatchDrop{
					name:          name,
					directoryPath: fullPath,
					retained:      retained,
					batch:         batch,
				})
				continue
			}

			switch strings.ToLower(filepath.Ext(name)) {
			case ".pb", ".txtpb", ".json":
				batch, decErr := decodeRemindersExportBatchFile(fullPath)
				if decErr != nil {
					failures = append(failures, fmt.Errorf("read reminders import %s: %w", name, decErr))
					continue
				}
				batches = append(batches, pendingRemindersBatchDrop{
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

func applyRemindersExportBatch(
	ctx context.Context,
	db *sql.DB,
	batchName string,
	batch *contract.RemindersExportBatch,
) (remindersUpdateStatistics, error) {
	var stats remindersUpdateStatistics
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer func() { _ = tx.Rollback() }()

	alreadyApplied, err := remindersImportWasApplied(ctx, tx, batchName)
	if err != nil || alreadyApplied {
		return stats, err
	}
	if err := mobilelog.Advance(ctx, tx, batch.GetLogPosition()); err != nil {
		return stats, err
	}

	deviceName := strings.TrimSpace(batch.GetDeviceName())

	for _, list := range batch.GetLists() {
		_, added, updated, err := upsertDeduplicatedReminderList(ctx, tx, list, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT, deviceName)
		if err != nil {
			return stats, err
		}
		if added {
			stats.listsAdded++
		} else if updated {
			stats.listsUpdated++
		}
	}

	for _, item := range batch.GetReminders() {
		_, added, updated, err := upsertDeduplicatedReminderItem(ctx, tx, item, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT, deviceName)
		if err != nil {
			return stats, err
		}
		if added {
			stats.remindersAdded++
		} else if updated {
			stats.remindersUpdated++
		}
	}

	for _, deletedID := range batch.GetDeletedExternalIdentifiers() {
		id, err := reminderIdentifierForReference(ctx, tx, reminderReferencePrefix, deletedID)
		if err != nil {
			return stats, err
		}
		removed, err := deleteReminderByIdentifier(ctx, tx, ReminderCanonicalIdentifier(id), batch.GetExportedAt())
		if err != nil {
			return stats, err
		}
		if removed {
			stats.remindersRemoved++
		}
	}

	if err := recordAppliedRemindersImport(ctx, tx, batchName, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT, deviceName, stats); err != nil {
		return stats, err
	}
	if err := tx.Commit(); err != nil {
		return stats, err
	}
	return stats, nil
}

func applyLocalMacRemindersSnapshot(
	ctx context.Context,
	db *sql.DB,
	snapshot localMacRemindersSnapshot,
) (remindersUpdateStatistics, error) {
	var stats remindersUpdateStatistics
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer func() { _ = tx.Rollback() }()

	for _, list := range snapshot.lists {
		_, added, updated, err := upsertDeduplicatedReminderList(ctx, tx, list, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE, "")
		if err != nil {
			return stats, err
		}
		if added {
			stats.listsAdded++
		} else if updated {
			stats.listsUpdated++
		}
	}

	observedMacCanonicalIDs := make(map[ReminderCanonicalIdentifier]struct{}, len(snapshot.reminders))
	for _, item := range snapshot.reminders {
		canonicalID, added, updated, err := upsertDeduplicatedReminderItem(ctx, tx, item, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE, "")
		if err != nil {
			return stats, err
		}
		if canonicalID != "" {
			observedMacCanonicalIDs[canonicalID] = struct{}{}
		}
		if added {
			stats.remindersAdded++
		} else if updated {
			stats.remindersUpdated++
		}
	}

	// Remove reminders explicitly soft-deleted in Apple Reminders (ZMARKEDFORDELETION = 1).
	for _, deletion := range snapshot.deletions {
		id, err := reminderIdentifierForReference(ctx, tx, reminderReferencePrefix, deletion.identifier)
		if err != nil {
			return stats, err
		}
		// A stale soft deletion must not also count as an absent Mac record.
		observedMacCanonicalIDs[ReminderCanonicalIdentifier(id)] = struct{}{}
		removed, err := deleteReminderByIdentifier(ctx, tx, ReminderCanonicalIdentifier(id), deletion.modifiedAt)
		if err != nil {
			return stats, err
		}
		if removed {
			stats.remindersRemoved++
		}
	}

	// Remove reminders that originated exclusively from Mac SQLite and are no
	// longer present in any local Mac Reminders store. Reminders that also have
	// REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT provenance are left untouched unless
	// explicitly deleted.
	rows, err := tx.QueryContext(
		ctx,
		"SELECT canonical_identifier FROM reminders_items WHERE contributing_source_origins=?",
		contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE.String(),
	)
	if err != nil {
		return stats, err
	}
	var staleMacOnlyIDs []ReminderCanonicalIdentifier
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return stats, err
		}
		canonicalID := ReminderCanonicalIdentifier(id)
		if _, stillPresent := observedMacCanonicalIDs[canonicalID]; !stillPresent {
			staleMacOnlyIDs = append(staleMacOnlyIDs, canonicalID)
		}
	}
	if err := rows.Close(); err != nil {
		return stats, err
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}
	for _, staleID := range staleMacOnlyIDs {
		removed, err := deleteReminderByCanonicalID(ctx, tx, staleID)
		if err != nil {
			return stats, err
		}
		if removed {
			stats.remindersRemoved++
		}
	}

	if err := tx.Commit(); err != nil {
		return stats, err
	}
	return stats, nil
}
