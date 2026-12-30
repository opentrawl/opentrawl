package health

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/health/proto/trawl/health"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/mobilelog"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/identity"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

// HealthImportsDirectoryForStateRoot is where devices or users drop immutable
// HealthKit batches, Apple Health exports, or HealthFit .fit files.
func HealthImportsDirectoryForStateRoot(stateRoot string) string {
	return filepath.Join(stateRoot, "health", "imports")
}

var (
	// ErrInvalidHealthKitBatch marks caller-supplied batch validation failures
	// so HTTP endpoints can separate 400 client errors from 500 storage errors.
	ErrInvalidHealthKitBatch = errors.New("invalid health ingest batch")
)

func StageHealthKitExportBatchBinaryImport(
	importsDirectory string,
	batch *contract.HealthKitExportBatch,
) (batchIdentifier string, duplicate bool, err error) {
	if err := validateHealthKitExportBatch(batch); err != nil {
		return "", false, fmt.Errorf("%w: %w", ErrInvalidHealthKitBatch, err)
	}
	return mobilelog.Append(importsDirectory, batch)
}

// StageHealthKitExportBatchImport validates batch and writes it as one new
// immutable import directory under importsDirectory. The directory appears
// complete or not at all: it is written under a dot name and then renamed.
func StageHealthKitExportBatchImport(importsDirectory string, batch *contract.HealthKitExportBatch) (string, error) {
	if err := validateHealthKitExportBatch(batch); err != nil {
		return "", err
	}
	if err := os.MkdirAll(importsDirectory, 0o700); err != nil {
		return "", err
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	importName := batch.GetExportedAt().AsTime().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix)
	staging := filepath.Join(importsDirectory, ".incoming-"+importName)
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", err
	}
	encoded, err := prototext.MarshalOptions{Multiline: true}.Marshal(batch)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staging, healthImportPrototextFileName), encoded, 0o600); err != nil {
		return "", err
	}
	return importName, os.Rename(staging, filepath.Join(importsDirectory, importName))
}

func validateHealthKitExportBatch(batch *contract.HealthKitExportBatch) error {
	if batch == nil {
		return errors.New("health export batch is empty")
	}
	if batch.GetExportedAt() == nil || batch.GetExportedAt().CheckValid() != nil {
		return errors.New("exported_at is required")
	}
	if strings.TrimSpace(batch.GetDeviceName()) == "" {
		return errors.New("device_name is required")
	}
	for index, workout := range batch.GetWorkouts() {
		if strings.TrimSpace(workout.GetHealthkitSampleUuid()) == "" || workout.GetStartTime() == nil || workout.GetEndTime() == nil {
			return fmt.Errorf("workouts[%d] needs healthkit_sample_uuid, start_time and end_time", index)
		}
	}
	for index, session := range batch.GetSleepSessions() {
		if strings.TrimSpace(session.GetHealthkitSampleUuid()) == "" || session.GetStartTime() == nil || session.GetEndTime() == nil {
			return fmt.Errorf("sleep_sessions[%d] needs healthkit_sample_uuid, start_time and end_time", index)
		}
	}
	for index, day := range batch.GetDailyMetrics() {
		if !healthCalendarDatePattern.MatchString(day.GetCalendarDate()) {
			return fmt.Errorf("daily_metrics[%d] needs calendar_date as YYYY-MM-DD", index)
		}
	}
	for index, sample := range batch.GetSamples() {
		if strings.TrimSpace(sample.GetHealthkitTypeIdentifier()) == "" || sample.GetStartTime() == nil {
			return fmt.Errorf("samples[%d] needs healthkit_type_identifier and start_time", index)
		}
	}
	for index, summary := range batch.GetActivitySummaries() {
		if !healthCalendarDatePattern.MatchString(summary.GetCalendarDate()) {
			return fmt.Errorf("activity_summaries[%d] needs calendar_date as YYYY-MM-DD", index)
		}
	}
	return validateHealthStatisticsWindow(batch)
}

func decodeHealthKitBatchFile(filePath string) (*contract.HealthKitExportBatch, error) {
	encoded, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	batch := &contract.HealthKitExportBatch{}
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
			// Fallback to protojson in case a JSON payload was saved without .json suffix.
			if jsonErr := protojson.Unmarshal(encoded, batch); jsonErr != nil {
				return nil, err
			}
		}
	}
	if err := validateHealthKitExportBatch(batch); err != nil {
		return nil, err
	}
	return batch, nil
}

type pendingHealthBatchDrop struct {
	name          string
	directoryPath string
	retained      bool
	batchFile     string
	exportedAt    time.Time
	position      *identity.MobileLogPosition
}

type pendingHealthFileDrop struct {
	name     string
	filePath string
	retained bool
	applied  bool
}

// A source import may commit in chunks or contain several FIT files. Record
// the whole drop only after the importer completes, before moving the file.
func (drop pendingHealthFileDrop) apply(ctx context.Context, db *sql.DB, importsDirectory string, progress func(string, int64, string)) (healthImportStatistics, error) {
	var stats healthImportStatistics
	destination := filepath.Join(importsDirectory, "applied", drop.name)
	if !drop.retained {
		if _, err := os.Lstat(destination); err == nil {
			return stats, errors.New("a retained export has this name; rename the new file before importing")
		} else if !errors.Is(err, os.ErrNotExist) {
			return stats, err
		}
	}
	if !drop.applied {
		var err error
		stats, err = importHealthSourcePath(ctx, db, drop.filePath, progress)
		if err != nil {
			return stats, err
		}
		if err := recordAppliedHealthImport(ctx, db, "drop:"+drop.name, "local_file", destination, "", stats.totalAdded(), stats.totalUpdated()); err != nil {
			return stats, err
		}
	}
	if !drop.retained {
		return stats, os.Rename(drop.filePath, destination)
	}
	return stats, nil
}

// Update replays all pending immutable HealthKit batches and dropped export
// files from <stateRoot>/health/imports/ into health.db, moving newly processed
// drops to imports/applied/.
func (app *App) Update(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureHealthArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	importsDirectory := filepath.Join(filepath.Dir(req.TrawlerArchivePaths.TrawlerArchivePath), "imports")
	if err := os.MkdirAll(filepath.Join(importsDirectory, "applied"), 0o700); err != nil {
		return nil, err
	}

	batchDrops, fileDrops, failures, err := readPendingHealthDrops(ctx, db, importsDirectory)
	if err != nil {
		return nil, err
	}

	progressFn := func(phase string, done int64, message string) {
		if req.ReportTrawlerCommandProgress != nil {
			req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: phase, Done: done, Message: message})
		}
	}

	if err := refreshWorkoutSearchText(ctx, db); err != nil {
		return nil, fmt.Errorf("refresh workout search: %w", err)
	}

	var totalStats healthImportStatistics
	// Publish live changes before starting history. Yield during long imports
	// so newly arrived live entries are visible at the next index commit.
	const historicalBatchesPerIndexCommit = 8
	totalBatchCount := int64(len(batchDrops))
	historicalCount := 0
	hasMore := false
	for index, pending := range batchDrops {
		if pending.position.GetHistorical() && !pending.retained {
			if historicalCount == historicalBatchesPerIndexCommit || (historicalCount == 0 && index > 0) {
				hasMore = true
				break
			}
			historicalCount++
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		batch, err := decodeHealthKitBatchFile(pending.batchFile)
		if err != nil {
			return nil, fmt.Errorf("read health import %s: %w", pending.name, err)
		}
		batchStats, applyErr := applyHealthKitExportBatch(ctx, db, pending.name, batch)
		if applyErr != nil {
			failures = append(failures, fmt.Errorf("apply health import %s: %w", pending.name, applyErr))
			continue
		}
		totalStats.merge(batchStats)
		if !pending.retained {
			if err := os.Rename(pending.directoryPath, filepath.Join(importsDirectory, "applied", pending.name)); err != nil {
				failures = append(failures, err)
			}
		}
		if req.ReportTrawlerCommandProgress != nil {
			req.ReportTrawlerCommandProgress(trawlkit.Progress{
				Phase:   "import",
				Done:    int64(index + 1),
				Total:   totalBatchCount,
				Message: pending.name,
			})
		}
	}

	for _, drop := range fileDrops {
		fileStats, importErr := drop.apply(ctx, db, importsDirectory, progressFn)
		if importErr != nil {
			failures = append(failures, fmt.Errorf("import %s: %w", drop.name, importErr))
			continue
		}
		totalStats.merge(fileStats)
	}

	return &update.TrawlerArchiveUpdateReport{
		ArchiveRecordCountAddedByThisUpdate:   proto.Uint64(totalStats.totalAdded()),
		ArchiveRecordCountUpdatedByThisUpdate: proto.Uint64(totalStats.totalUpdated()),
		ArchiveRecordCountRemovedByThisUpdate: proto.Uint64(totalStats.recordsRemoved),
		HasPendingArchivePages:                hasMore,
	}, errors.Join(failures...)
}

func readPendingHealthDrops(
	ctx context.Context,
	db *sql.DB,
	importsDirectory string,
) ([]pendingHealthBatchDrop, []pendingHealthFileDrop, []error, error) {
	var batches []pendingHealthBatchDrop
	var files []pendingHealthFileDrop
	var failures []error

	applied, err := trawlkit.ReadAppliedArchiveImportNames(db.QueryContext(ctx, "SELECT name FROM health_imports"))
	if err != nil {
		return nil, nil, nil, err
	}
	for _, base := range []string{importsDirectory, filepath.Join(importsDirectory, "applied")} {
		entries, err := os.ReadDir(base)
		if err != nil {
			return nil, nil, nil, err
		}
		retained := base != importsDirectory
		for _, entry := range entries {
			name := entry.Name()
			if name == "applied" || strings.HasPrefix(name, ".") || (retained && applied[name]) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, err
			}
			fullPath := filepath.Join(base, name)
			batchFile := fullPath
			if entry.IsDir() {
				batchFile = filepath.Join(fullPath, healthImportBinaryProtobufFileName)
				if _, err := os.Stat(batchFile); errors.Is(err, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, healthImportPrototextFileName)
				}
				if _, err := os.Stat(batchFile); errors.Is(err, os.ErrNotExist) {
					batchFile = filepath.Join(fullPath, healthImportJSONFileName)
				}
			} else {
				switch strings.ToLower(filepath.Ext(name)) {
				case ".zip", ".xml", ".fit":
					if !retained || !applied["drop:"+name] {
						files = append(files, pendingHealthFileDrop{name: name, filePath: fullPath, retained: retained, applied: applied["drop:"+name]})
					}
					continue
				case ".pb", ".txtpb", ".json":
				default:
					continue
				}
			}
			// Retain only ordering metadata until application. A full history can
			// contain millions of samples and must fit in memory one batch at a time.
			batch, err := decodeHealthKitBatchFile(batchFile)
			if err != nil {
				failures = append(failures, fmt.Errorf("read health import %s: %w", name, err))
				continue
			}
			batches = append(batches, pendingHealthBatchDrop{name: name, directoryPath: fullPath, retained: retained, batchFile: batchFile, exportedAt: batch.GetExportedAt().AsTime(), position: batch.GetLogPosition()})
		}
	}
	sort.Slice(batches, func(i, j int) bool {
		lhs, rhs := batches[i].position, batches[j].position
		if lhs != nil || rhs != nil {
			return mobilelog.Before(lhs, rhs)
		}
		left, right := batches[i].exportedAt, batches[j].exportedAt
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

func applyHealthKitExportBatch(ctx context.Context, db *sql.DB, name string, batch *contract.HealthKitExportBatch) (healthImportStatistics, error) {
	var stats healthImportStatistics
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer func() { _ = tx.Rollback() }()

	alreadyApplied, err := healthImportWasApplied(ctx, tx, name)
	if err != nil || alreadyApplied {
		return stats, err
	}
	if err := mobilelog.Advance(ctx, tx, batch.GetLogPosition()); err != nil {
		return stats, err
	}

	sampleStmt, err := tx.PrepareContext(ctx, insertHealthSampleSQL)
	if err != nil {
		return stats, err
	}
	defer func() { _ = sampleStmt.Close() }()

	exportedAt := prototext.Format(batch.GetExportedAt())
	deviceName := batch.GetDeviceName()

	// Workouts (deduplicated against Apple Health XML and HealthFit .fit).
	for _, workout := range batch.GetWorkouts() {
		deleted, err := healthUUIDDeleted(ctx, tx, workout.GetHealthkitSampleUuid())
		if err != nil {
			return stats, err
		}
		if deleted {
			continue
		}
		prov := &contract.HealthWorkoutSourceProvenance{
			SourceKind:       workoutSourceKindHealthKitBatch,
			SourceName:       workout.GetSourceName(),
			SourceIdentifier: workout.GetHealthkitSampleUuid(),
			ImportedFileName: name,
		}
		_, added, updated, dedup, wErr := upsertDeduplicatedWorkout(ctx, tx, workout, prov, deviceName, exportedAt)
		if wErr != nil {
			return stats, wErr
		}
		if added {
			stats.workoutsAdded++
		}
		if updated {
			stats.workoutsUpdated++
		}
		if dedup {
			stats.workoutsDeduplicated++
		}
	}

	// Sleep also arrives as a generic sample in some exports.
	for _, session := range batch.GetSleepSessions() {
		added, err := storeHealthSleepSession(ctx, tx, session, deviceName, exportedAt, workoutSourceKindHealthKitBatch)
		if err != nil {
			return stats, err
		}
		if added {
			stats.sleepStagesAdded++
		}
	}

	if err := stats.applyDailyHealthStatistics(ctx, tx, batch, exportedAt); err != nil {
		return stats, err
	}

	// HealthKit quantity & category samples.
	for _, sample := range batch.GetSamples() {
		added, insErr := insertHealthSampleRow(ctx, sampleStmt, sample, name)
		if insErr != nil {
			return stats, insErr
		}
		if added {
			stats.samplesAdded++
		}
		if added && sample.GetHealthkitTypeIdentifier() == "HKCategoryTypeIdentifierSleepAnalysis" {
			sleepAdded, sErr := upsertSleepFromSample(ctx, tx, sample, name)
			if sErr != nil {
				return stats, sErr
			}
			if sleepAdded {
				stats.sleepStagesAdded++
			}
		}
	}

	for _, corr := range batch.GetCorrelations() {
		deleted, err := healthUUIDDeleted(ctx, tx, corr.GetReferenceIdentifier())
		if err != nil {
			return stats, err
		}
		if deleted {
			continue
		}
		id := strings.TrimSpace(corr.GetReferenceIdentifier())
		if id == "" {
			id = deterministicHealthHash("correlation", corr.GetCorrelationTypeIdentifier(), formatUnixForHash(corr.GetStartTime()), corr.GetSourceName())
			corr.ReferenceIdentifier = id
		}
		ref := healthRecordReference(healthRecordKindCorrelation, id)
		startUnix := corr.GetStartTime().GetSeconds()
		endUnix := startUnix
		if corr.GetEndTime() != nil {
			endUnix = corr.GetEndTime().GetSeconds()
		}
		calDate := localCalendarDateForUnixAndOffset(startUnix, corr.GetUtcOffsetSeconds())
		added, _, cErr := upsertStoredHealthRecord(ctx, tx, ref, healthRecordKindCorrelation,
			startUnix, endUnix, corr.GetUtcOffsetSeconds(), calDate, corr, deviceName, exportedAt, name)
		if cErr != nil {
			return stats, cErr
		}
		if added {
			stats.correlationsAdded++
		}
		for _, comp := range corr.GetComponentSamples() {
			compAdded, insErr := insertHealthSampleRow(ctx, sampleStmt, comp, name)
			if insErr != nil {
				return stats, insErr
			}
			if compAdded {
				stats.samplesAdded++
			}
		}
	}

	for _, summary := range batch.GetActivitySummaries() {
		dayStart, err := time.Parse(time.DateOnly, summary.GetCalendarDate())
		if err != nil {
			return stats, err
		}
		ref := healthRecordReference(healthRecordKindActivitySummary, summary.GetCalendarDate())
		if batch.GetLogPosition().GetHistorical() {
			var exists bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM health_records WHERE reference=?)", ref).Scan(&exists); err != nil {
				return stats, err
			}
			if exists {
				continue
			}
		}
		added, changed, aErr := upsertStoredHealthRecord(ctx, tx, ref, healthRecordKindActivitySummary,
			dayStart.Unix(), dayStart.AddDate(0, 0, 1).Unix()-1, 0, summary.GetCalendarDate(),
			summary, deviceName, exportedAt, name)
		if aErr != nil {
			return stats, aErr
		}
		if added {
			stats.activitySummariesAdded++
		} else if changed {
			stats.dailyMetricsUpdated++
		}
	}

	for _, ecg := range batch.GetElectrocardiograms() {
		deleted, err := healthUUIDDeleted(ctx, tx, ecg.GetReferenceIdentifier())
		if err != nil {
			return stats, err
		}
		if deleted {
			continue
		}
		id := strings.TrimSpace(ecg.GetReferenceIdentifier())
		if id == "" {
			id = deterministicHealthHash("ecg", formatUnixForHash(ecg.GetRecordedTime()), ecg.GetClassification())
			ecg.ReferenceIdentifier = id
		}
		ref := healthRecordReference(healthRecordKindECG, id)
		recUnix := int64(0)
		if ecg.GetRecordedTime() != nil {
			recUnix = ecg.GetRecordedTime().GetSeconds()
		}
		calDate := localCalendarDateForUnixAndOffset(recUnix, ecg.GetUtcOffsetSeconds())
		added, _, eErr := upsertStoredHealthRecord(ctx, tx, ref, healthRecordKindECG,
			recUnix, recUnix, ecg.GetUtcOffsetSeconds(), calDate, ecg, deviceName, exportedAt, name)
		if eErr != nil {
			return stats, eErr
		}
		if added {
			stats.ecgsAdded++
		}
	}

	for _, audiogram := range batch.GetAudiograms() {
		deleted, err := healthUUIDDeleted(ctx, tx, audiogram.GetReferenceIdentifier())
		if err != nil {
			return stats, err
		}
		if deleted {
			continue
		}
		id := strings.TrimSpace(audiogram.GetReferenceIdentifier())
		if id == "" {
			id = deterministicHealthHash("audiogram", formatUnixForHash(audiogram.GetStartTime()), audiogram.GetSourceName())
			audiogram.ReferenceIdentifier = id
		}
		ref := healthRecordReference(healthRecordKindAudiogram, id)
		startUnix := int64(0)
		if audiogram.GetStartTime() != nil {
			startUnix = audiogram.GetStartTime().GetSeconds()
		}
		endUnix := startUnix
		if audiogram.GetEndTime() != nil {
			endUnix = audiogram.GetEndTime().GetSeconds()
		}
		calDate := localCalendarDateForUnixAndOffset(startUnix, audiogram.GetUtcOffsetSeconds())
		added, _, auErr := upsertStoredHealthRecord(ctx, tx, ref, healthRecordKindAudiogram,
			startUnix, endUnix, audiogram.GetUtcOffsetSeconds(), calDate, audiogram, deviceName, exportedAt, name)
		if auErr != nil {
			return stats, auErr
		}
		if added {
			stats.audiogramsAdded++
		}
	}

	for _, clinical := range batch.GetClinicalRecords() {
		deleted, err := healthUUIDDeleted(ctx, tx, clinical.GetReferenceIdentifier())
		if err != nil {
			return stats, err
		}
		if deleted {
			continue
		}
		id := strings.TrimSpace(clinical.GetReferenceIdentifier())
		if id == "" {
			id = deterministicHealthHash("clinical", clinical.GetClinicalTypeIdentifier(), clinical.GetDisplayName(), clinical.GetSourceName())
			clinical.ReferenceIdentifier = id
		}
		ref := healthRecordReference(healthRecordKindClinical, id)
		recUnix := int64(0)
		if clinical.GetRecordedTime() != nil {
			recUnix = clinical.GetRecordedTime().GetSeconds()
		}
		calDate := ""
		if recUnix > 0 {
			calDate = localCalendarDateForUnixAndOffset(recUnix, clinical.GetUtcOffsetSeconds())
		}
		added, _, clErr := upsertStoredHealthRecord(ctx, tx, ref, healthRecordKindClinical,
			recUnix, recUnix, clinical.GetUtcOffsetSeconds(), calDate, clinical, deviceName, exportedAt, name)
		if clErr != nil {
			return stats, clErr
		}
		if added {
			stats.clinicalRecordsAdded++
		}
	}

	for _, rawUUID := range batch.GetDeletedHealthkitSampleUuids() {
		uuid := strings.ToLower(strings.TrimSpace(rawUUID))
		if uuid == "" {
			continue
		}
		if err := stats.deleteHealthKitObject(ctx, tx, uuid); err != nil {
			return stats, err
		}
	}

	if err := refreshDailyHealthSamples(ctx, tx); err != nil {
		return stats, err
	}
	if err := recordAppliedHealthImport(ctx, tx, name, "healthkit_batch", name, "", stats.totalAdded(), stats.totalUpdated()); err != nil {
		return stats, err
	}
	if err := sampleStmt.Close(); err != nil {
		return stats, err
	}
	if err := tx.Commit(); err != nil {
		return stats, err
	}
	stats.filesProcessed++
	return stats, nil
}

// importHealthSourcePath imports any supported local file or directory:
// Apple Health export.zip, export.xml, extracted Apple Health export folder,
// HealthFit .fit file or directory of .fit files, or HealthKit batch .txtpb/.json.
func importHealthSourcePath(
	ctx context.Context,
	db *sql.DB,
	inputPath string,
	reportProgress func(phase string, done int64, message string),
) (healthImportStatistics, error) {
	absPath, err := filepath.Abs(strings.TrimSpace(inputPath))
	if err != nil {
		return healthImportStatistics{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return healthImportStatistics{}, fmt.Errorf("cannot read %s: %w", inputPath, err)
	}
	if info.IsDir() {
		return importHealthDirectory(ctx, db, absPath, reportProgress)
	}
	ext := strings.ToLower(filepath.Ext(absPath))
	switch ext {
	case ".zip":
		stats, err := importAppleHealthZip(ctx, db, absPath, reportProgress)
		if err != nil {
			return stats, err
		}
		err = recordAppliedHealthImport(ctx, db, "zip:"+deterministicHealthHash(absPath, fmt.Sprintf("%d:%d", info.Size(), info.ModTime().Unix())),
			"apple_health_zip", absPath, "", stats.totalAdded(), stats.totalUpdated())
		return stats, err
	case ".xml":
		stats, err := importAppleHealthXMLFile(ctx, db, absPath, reportProgress)
		if err != nil {
			return stats, err
		}
		err = recordAppliedHealthImport(ctx, db, "xml:"+deterministicHealthHash(absPath, fmt.Sprintf("%d:%d", info.Size(), info.ModTime().Unix())),
			"apple_health_xml", absPath, "", stats.totalAdded(), stats.totalUpdated())
		return stats, err
	case ".fit":
		return importFITFile(ctx, db, absPath)
	case ".txtpb", ".json":
		batch, decErr := decodeHealthKitBatchFile(absPath)
		if decErr != nil {
			return healthImportStatistics{}, fmt.Errorf("parse HealthKit batch %s: %w", filepath.Base(absPath), decErr)
		}
		batchName := "batch:" + deterministicHealthHash(absPath, fmt.Sprintf("%d:%d", info.Size(), info.ModTime().Unix()))
		return applyHealthKitExportBatch(ctx, db, batchName, batch)
	default:
		return healthImportStatistics{}, fmt.Errorf("unsupported health import format %q (expected .zip, .xml, .fit, .txtpb, .json, or directory)", ext)
	}
}

func importHealthDirectory(
	ctx context.Context,
	db *sql.DB,
	dirPath string,
	reportProgress func(phase string, done int64, message string),
) (healthImportStatistics, error) {
	var stats healthImportStatistics

	// Check for Apple Health export.xml inside this directory or apple_health_export/.
	for _, candidate := range []string{
		filepath.Join(dirPath, "export.xml"),
		filepath.Join(dirPath, "apple_health_export", "export.xml"),
	} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			xmlStats, xmlErr := importAppleHealthXMLFile(ctx, db, candidate, reportProgress)
			stats.merge(xmlStats)
			if xmlErr != nil {
				return stats, xmlErr
			}
			break
		}
	}

	// Collect all .fit, .zip, and .txtpb files under the directory.
	var fitFiles []string
	var zipFiles []string
	var batchFiles []string
	if err := filepath.WalkDir(dirPath, func(p string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if entry.IsDir() {
			if strings.HasPrefix(entry.Name(), ".") && p != dirPath {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(entry.Name(), ".") {
			return nil
		}
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".fit":
			fitFiles = append(fitFiles, p)
		case ".zip":
			zipFiles = append(zipFiles, p)
		case ".txtpb":
			batchFiles = append(batchFiles, p)
		}
		return nil
	}); err != nil {
		return stats, err
	}

	sort.Strings(zipFiles)
	for _, zp := range zipFiles {
		zipStats, zipErr := importAppleHealthZip(ctx, db, zp, reportProgress)
		stats.merge(zipStats)
		if zipErr != nil {
			return stats, zipErr
		}
	}

	sort.Strings(fitFiles)
	var fitFailures []error
	for i, fp := range fitFiles {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		fitStats, fitErr := importFITFile(ctx, db, fp)
		if fitErr != nil {
			fitFailures = append(fitFailures, fitErr)
			continue
		}
		stats.merge(fitStats)
		if reportProgress != nil && (i+1)%50 == 0 {
			reportProgress("import_healthfit_fit", int64(i+1), fmt.Sprintf("Imported %d of %d .fit files", i+1, len(fitFiles)))
		}
	}

	sort.Strings(batchFiles)
	for _, bp := range batchFiles {
		batch, decErr := decodeHealthKitBatchFile(bp)
		if decErr != nil {
			fitFailures = append(fitFailures, fmt.Errorf("parse %s: %w", filepath.Base(bp), decErr))
			continue
		}
		batchStats, applyErr := applyHealthKitExportBatch(ctx, db, "file:"+filepath.Base(bp)+":"+deterministicHealthHash(bp), batch)
		if applyErr != nil {
			fitFailures = append(fitFailures, applyErr)
			continue
		}
		stats.merge(batchStats)
	}

	if stats.filesProcessed == 0 && stats.filesSkipped == 0 && len(fitFailures) == 0 {
		return stats, fmt.Errorf("no Apple Health export.xml, .zip, .fit, or HealthKit batch files found in %s", dirPath)
	}
	return stats, errors.Join(fitFailures...)
}
