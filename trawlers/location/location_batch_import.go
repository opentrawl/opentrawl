package location

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	contract "github.com/opentrawl/opentrawl/trawlers/location/proto/trawl/location"
	"github.com/opentrawl/opentrawl/trawlkit"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

// LocationImportsDirectoryForStateRoot is where devices or users stage
// immutable LocationExportBatch payloads or drop Dawarich/GPX exports.
func LocationImportsDirectoryForStateRoot(stateRoot string) string {
	return filepath.Join(stateRoot, "location", "imports")
}

var (
	// ErrInvalidLocationBatch marks caller-supplied batch validation failures
	// so HTTP endpoints can separate 400 client errors from 500 storage errors.
	ErrInvalidLocationBatch                  = errors.New("invalid location ingest batch")
	safeLocationClientBatchIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
)

// StageLocationExportBatchBinaryImport validates batch and writes it as one
// immutable binary protobuf import directory under importsDirectory. When a
// client supplies client_batch_identifier (or retries the exact same payload),
// an already-staged or already-applied batch is reported as a duplicate without
// rewriting disk state.
func StageLocationExportBatchBinaryImport(
	importsDirectory string,
	batch *contract.LocationExportBatch,
) (batchIdentifier string, duplicate bool, err error) {
	if err := validateLocationExportBatch(batch); err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrInvalidLocationBatch, err)
	}
	clientID := strings.TrimSpace(batch.GetClientBatchIdentifier())
	if clientID != "" {
		if !safeLocationClientBatchIdentifierPattern.MatchString(clientID) || strings.EqualFold(clientID, "applied") {
			return "", false, fmt.Errorf("%w: client_batch_identifier must use letters, digits, dots, underscores, or hyphens (max 80 chars, not \"applied\")", ErrInvalidLocationBatch)
		}
	}
	if err := os.MkdirAll(importsDirectory, 0o700); err != nil {
		return "", false, err
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(batch)
	if err != nil {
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
	if err := os.WriteFile(filepath.Join(staging, locationImportBinaryProtobufFileName), encoded, 0o600); err != nil {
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

func validateLocationExportBatch(batch *contract.LocationExportBatch) error {
	if batch == nil {
		return errors.New("location export batch is empty")
	}
	if batch.GetExportedAt() == nil || batch.GetExportedAt().CheckValid() != nil {
		return errors.New("exported_at is required")
	}
	if strings.TrimSpace(batch.GetDeviceName()) == "" {
		return errors.New("device_name is required")
	}
	for index, point := range batch.GetPoints() {
		if err := validateLocationPointFields(point); err != nil {
			return fmt.Errorf("points[%d]: %w", index, err)
		}
	}
	for index, visit := range batch.GetVisits() {
		if err := validateLocationVisitFields(visit); err != nil {
			return fmt.Errorf("visits[%d]: %w", index, err)
		}
	}
	return nil
}

func decodeLocationBatchFile(filePath string) (*contract.LocationExportBatch, error) {
	encoded, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	batch := &contract.LocationExportBatch{}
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
	if err := validateLocationExportBatch(batch); err != nil {
		return nil, err
	}
	return batch, nil
}

type pendingLocationBatchDrop struct {
	name          string
	directoryPath string
	retained      bool
	batch         *contract.LocationExportBatch
}

type pendingLocationFileDrop struct {
	name     string
	filePath string
	kind     string // "dawarich" or "gpx"
	retained bool
}

func locationFileDropImportRecordKey(fileName string) string {
	return "drop:" + fileName
}

// Update replays all pending immutable LocationExportBatch drops and dropped
// Dawarich/GPX files from <stateRoot>/location/imports/ into location.db,
// moving newly processed drops to imports/applied/.
func (app *App) Update(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	importsDirectory := filepath.Join(filepath.Dir(req.TrawlerArchivePaths.TrawlerArchivePath), "imports")
	if err := os.MkdirAll(filepath.Join(importsDirectory, "applied"), 0o700); err != nil {
		return nil, err
	}

	batchDrops, fileDrops, failures, err := readPendingLocationDrops(ctx, db, importsDirectory)
	if err != nil {
		return nil, err
	}

	var totalStats locationImportStatistics
	for _, pending := range batchDrops {
		batchStats, applyErr := applyLocationExportBatch(ctx, db, pending.name, pending.batch)
		if applyErr != nil {
			failures = append(failures, fmt.Errorf("apply location import %s: %w", pending.name, applyErr))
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

	progressFn := func(phase string, done int64, message string) {
		if req.ReportTrawlerCommandProgress != nil {
			req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: phase, Done: done, Message: message})
		}
	}
	for _, drop := range fileDrops {
		var (
			fileStats locationImportStatistics
			importErr error
		)
		switch drop.kind {
		case "gpx":
			fileStats, importErr = importGPXPath(ctx, db, drop.filePath, progressFn)
		default:
			fileStats, importErr = importDawarichPath(ctx, db, drop.filePath, progressFn)
		}
		if importErr != nil {
			failures = append(failures, fmt.Errorf("import %s: %w", drop.name, importErr))
			continue
		}
		totalStats.merge(fileStats)
		if err := recordAppliedLocationImport(ctx, db, locationFileDropImportRecordKey(drop.name), drop.kind, drop.filePath, "", fileStats); err != nil {
			failures = append(failures, err)
		}
		if drop.retained {
			continue
		}
		if err := os.Rename(drop.filePath, filepath.Join(importsDirectory, "applied", drop.name)); err != nil {
			failures = append(failures, err)
		}
	}

	if totalStats.totalAdded() > 0 || totalStats.totalUpdated() > 0 {
		if err := refreshLocationDailySearchIndex(ctx, db); err != nil {
			failures = append(failures, err)
		}
	}

	return &update.TrawlerArchiveUpdateReport{
		ArchiveRecordCountAddedByThisUpdate:   proto.Uint64(totalStats.totalAdded()),
		ArchiveRecordCountUpdatedByThisUpdate: proto.Uint64(totalStats.totalUpdated()),
		ArchiveRecordCountRemovedByThisUpdate: proto.Uint64(0),
	}, errors.Join(failures...)
}

func readPendingLocationDrops(
	ctx context.Context,
	db *sql.DB,
	importsDirectory string,
) ([]pendingLocationBatchDrop, []pendingLocationFileDrop, []error, error) {
	var batches []pendingLocationBatchDrop
	var files []pendingLocationFileDrop
	var failures []error

	for _, base := range []string{importsDirectory, filepath.Join(importsDirectory, "applied")} {
		entries, err := os.ReadDir(base)
		if err != nil {
			return nil, nil, nil, err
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
					applied, err := locationImportWasApplied(ctx, db, name)
					if err != nil {
						return nil, nil, nil, err
					}
					if applied {
						continue
					}
				}
				batchFile := filepath.Join(fullPath, locationImportBinaryProtobufFileName)
				if _, statErr := os.Stat(batchFile); errors.Is(statErr, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, locationImportPrototextFileName)
				}
				if _, statErr := os.Stat(batchFile); errors.Is(statErr, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, locationImportJSONFileName)
				}
				batch, decErr := decodeLocationBatchFile(batchFile)
				if decErr != nil {
					failures = append(failures, fmt.Errorf("read location import %s: %w", name, decErr))
					continue
				}
				batches = append(batches, pendingLocationBatchDrop{
					name:          name,
					directoryPath: fullPath,
					retained:      retained,
					batch:         batch,
				})
				continue
			}

			ext := strings.ToLower(filepath.Ext(name))
			switch ext {
			case ".pb", ".txtpb":
				if retained {
					applied, err := locationImportWasApplied(ctx, db, name)
					if err != nil {
						return nil, nil, nil, err
					}
					if applied {
						continue
					}
				}
				batch, decErr := decodeLocationBatchFile(fullPath)
				if decErr != nil {
					failures = append(failures, fmt.Errorf("read location import %s: %w", name, decErr))
					continue
				}
				batches = append(batches, pendingLocationBatchDrop{
					name:          name,
					directoryPath: fullPath,
					retained:      retained,
					batch:         batch,
				})
			case ".gpx":
				if retained {
					applied, err := locationImportWasApplied(ctx, db, locationFileDropImportRecordKey(name))
					if err != nil {
						return nil, nil, nil, err
					}
					if applied {
						continue
					}
				}
				files = append(files, pendingLocationFileDrop{
					name:     name,
					filePath: fullPath,
					kind:     "gpx",
					retained: retained,
				})
			case ".geojson", ".csv", ".ndjson", ".jsonl":
				if retained {
					applied, err := locationImportWasApplied(ctx, db, locationFileDropImportRecordKey(name))
					if err != nil {
						return nil, nil, nil, err
					}
					if applied {
						continue
					}
				}
				files = append(files, pendingLocationFileDrop{
					name:     name,
					filePath: fullPath,
					kind:     "dawarich",
					retained: retained,
				})
			case ".json":
				if retained {
					appliedAsDrop, err := locationImportWasApplied(ctx, db, locationFileDropImportRecordKey(name))
					if err != nil {
						return nil, nil, nil, err
					}
					if appliedAsDrop {
						continue
					}
					appliedAsBatch, err := locationImportWasApplied(ctx, db, name)
					if err != nil {
						return nil, nil, nil, err
					}
					if appliedAsBatch {
						continue
					}
				}
				// Distinguish LocationExportBatch JSON from Dawarich GeoJSON/JSON drops.
				if batch, decErr := decodeLocationBatchFile(fullPath); decErr == nil {
					batches = append(batches, pendingLocationBatchDrop{
						name:          name,
						directoryPath: fullPath,
						retained:      retained,
						batch:         batch,
					})
				} else {
					files = append(files, pendingLocationFileDrop{
						name:     name,
						filePath: fullPath,
						kind:     "dawarich",
						retained: retained,
					})
				}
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
	sort.Slice(files, func(i, j int) bool {
		return files[i].name < files[j].name
	})
	return batches, files, failures, nil
}

func applyLocationExportBatch(
	ctx context.Context,
	db *sql.DB,
	name string,
	batch *contract.LocationExportBatch,
) (locationImportStatistics, error) {
	var stats locationImportStatistics
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer func() { _ = tx.Rollback() }()

	alreadyApplied, err := locationImportWasApplied(ctx, tx, name)
	if err != nil || alreadyApplied {
		if alreadyApplied {
			stats.filesSkipped++
		}
		return stats, err
	}

	pointStmt, err := tx.PrepareContext(ctx, insertLocationPointSQL)
	if err != nil {
		return stats, err
	}
	defer func() { _ = pointStmt.Close() }()

	deviceName := strings.TrimSpace(batch.GetDeviceName())
	for _, point := range batch.GetPoints() {
		if point == nil {
			continue
		}
		if strings.TrimSpace(point.GetSourceName()) == "" && deviceName != "" {
			cloned := proto.Clone(point).(*contract.LocationPoint)
			cloned.SourceName = deviceName
			point = cloned
		}
		added, skipped, insErr := insertLocationPointRow(ctx, pointStmt, point, deviceName, name)
		if insErr != nil {
			return stats, insErr
		}
		if added {
			stats.pointsAdded++
		}
		if skipped {
			stats.pointsSkipped++
		}
	}

	for _, visit := range batch.GetVisits() {
		if visit == nil {
			continue
		}
		if strings.TrimSpace(visit.GetSourceName()) == "" && deviceName != "" {
			cloned := proto.Clone(visit).(*contract.LocationVisit)
			cloned.SourceName = deviceName
			visit = cloned
		}
		added, updated, vErr := upsertLocationVisitRow(ctx, tx, visit, deviceName)
		if vErr != nil {
			return stats, vErr
		}
		if added {
			stats.visitsAdded++
		}
		if updated {
			stats.visitsUpdated++
		}
	}

	if err := pointStmt.Close(); err != nil {
		return stats, err
	}
	if err := recordAppliedLocationImport(ctx, tx, name, "location_batch", name, "", stats); err != nil {
		return stats, err
	}
	if err := tx.Commit(); err != nil {
		return stats, err
	}
	stats.filesProcessed++
	return stats, nil
}
