// Package health archives Apple Health exports, HealthFit .fit workout files,
// and incremental HealthKit device batches into one local SQLite archive and
// emits bounded high-signal records into the unified OpenTrawl search index.
package health

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/health/proto/trawl/health"
	"github.com/opentrawl/opentrawl/trawlkit"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const healthArchiveSchema = trawlkit.ArchiveIndexOriginSchema + `
CREATE TABLE IF NOT EXISTS health_samples (
  content_hash TEXT NOT NULL,
  sample_uuid TEXT COLLATE NOCASE NOT NULL DEFAULT '',
  healthkit_type TEXT NOT NULL,
  calendar_date TEXT NOT NULL,
  start_unix INTEGER NOT NULL,
  end_unix INTEGER NOT NULL,
  creation_unix INTEGER NOT NULL DEFAULT 0,
  utc_offset_seconds INTEGER NOT NULL DEFAULT 0,
  unit TEXT NOT NULL DEFAULT '',
  raw_value TEXT NOT NULL DEFAULT '',
  numeric_value REAL,
  source_name TEXT NOT NULL DEFAULT '',
  source_version TEXT NOT NULL DEFAULT '',
  device TEXT NOT NULL DEFAULT '',
  metadata_json TEXT NOT NULL DEFAULT '',
  import_origin TEXT NOT NULL DEFAULT '',
  utc_offset_from_device_time_zone INTEGER NOT NULL DEFAULT 0,
  event_reference TEXT GENERATED ALWAYS AS (
    CASE WHEN healthkit_type GLOB 'HKCategoryTypeIdentifier*' AND healthkit_type NOT IN (
      'HKCategoryTypeIdentifierSleepAnalysis', 'HKCategoryTypeIdentifierAppleStandHour',
      'HKCategoryTypeIdentifierHandwashingEvent', 'HKCategoryTypeIdentifierToothbrushingEvent'
    ) THEN 'health:event/' || coalesce(nullif(lower(sample_uuid),''), content_hash) END
  ) VIRTUAL
);
CREATE INDEX IF NOT EXISTS idx_health_samples_type_start ON health_samples(healthkit_type, start_unix DESC);
CREATE INDEX IF NOT EXISTS idx_health_samples_type_date ON health_samples(healthkit_type, calendar_date DESC);
CREATE UNIQUE INDEX IF NOT EXISTS health_sample_identity ON health_samples(sample_uuid) WHERE sample_uuid != '';
CREATE UNIQUE INDEX IF NOT EXISTS health_xml_sample_identity ON health_samples(content_hash) WHERE sample_uuid = '';
CREATE INDEX IF NOT EXISTS health_notable_events ON health_samples(event_reference) WHERE event_reference IS NOT NULL;

CREATE TABLE IF NOT EXISTS health_deleted_uuids (
  sample_uuid TEXT COLLATE NOCASE PRIMARY KEY
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS health_daily_samples (
  calendar_date TEXT NOT NULL,
  healthkit_type TEXT NOT NULL,
  unit TEXT NOT NULL,
  sample_count INTEGER NOT NULL,
  sum_value REAL,
  average_value REAL,
  minimum_value REAL,
  maximum_value REAL,
  total_seconds INTEGER NOT NULL,
  newest_start_unix INTEGER NOT NULL,
  PRIMARY KEY(calendar_date, healthkit_type)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS health_statistics_coverage (
  healthkit_type TEXT NOT NULL,
  first_date TEXT NOT NULL,
  last_date TEXT NOT NULL,
  PRIMARY KEY(healthkit_type,first_date)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS health_changed_metrics (
  calendar_date TEXT NOT NULL,
  healthkit_type TEXT NOT NULL,
  PRIMARY KEY(calendar_date, healthkit_type)
) WITHOUT ROWID;

-- Replacing a reference gives it the next revision. Keep only the last
-- change, including deletions, until the archive itself is removed.
CREATE TABLE IF NOT EXISTS health_index_changes (
  revision INTEGER PRIMARY KEY,
  reference TEXT NOT NULL UNIQUE,
  calendar_date TEXT
);

-- An XML export lacks UUIDs. Prefer identified samples in either import
-- order, without conflating distinct objects that share a measurement.
CREATE TRIGGER IF NOT EXISTS health_skip_duplicate_xml BEFORE INSERT ON health_samples
WHEN NEW.sample_uuid = '' AND EXISTS (
  SELECT 1 FROM health_samples WHERE healthkit_type = NEW.healthkit_type
    AND start_unix = NEW.start_unix AND content_hash = NEW.content_hash
) BEGIN
  SELECT RAISE(IGNORE);
END;

CREATE TRIGGER IF NOT EXISTS health_sample_insert AFTER INSERT ON health_samples BEGIN
  DELETE FROM health_samples WHERE sample_uuid = '' AND content_hash = NEW.content_hash AND NEW.sample_uuid != '';
  INSERT OR IGNORE INTO health_changed_metrics VALUES (NEW.calendar_date, NEW.healthkit_type);
  INSERT OR REPLACE INTO health_index_changes(reference) SELECT NEW.event_reference WHERE NEW.event_reference IS NOT NULL;
END;
CREATE TRIGGER IF NOT EXISTS health_sample_delete AFTER DELETE ON health_samples BEGIN
  INSERT OR IGNORE INTO health_changed_metrics VALUES (OLD.calendar_date, OLD.healthkit_type);
  INSERT OR REPLACE INTO health_index_changes(reference) SELECT OLD.event_reference WHERE OLD.event_reference IS NOT NULL;
END;

CREATE TABLE IF NOT EXISTS health_records (
  reference TEXT PRIMARY KEY,
  record_kind TEXT NOT NULL,
  start_unix INTEGER NOT NULL,
  end_unix INTEGER NOT NULL,
  utc_offset_seconds INTEGER NOT NULL DEFAULT 0,
  calendar_date TEXT NOT NULL DEFAULT '',
  record BLOB NOT NULL,
  device_name TEXT NOT NULL DEFAULT '',
  exported_at TEXT NOT NULL DEFAULT '',
  source_provenance TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_health_records_kind_start ON health_records(record_kind, start_unix DESC);
CREATE INDEX IF NOT EXISTS idx_health_records_kind_date ON health_records(record_kind, calendar_date DESC);

CREATE TABLE IF NOT EXISTS health_workout_aliases (
  alias_key TEXT PRIMARY KEY,
  workout_reference TEXT NOT NULL,
  source_workout BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS health_workout_contributors ON health_workout_aliases(workout_reference);

CREATE VIRTUAL TABLE IF NOT EXISTS health_search USING fts5(reference UNINDEXED, body);

CREATE TRIGGER IF NOT EXISTS health_record_insert AFTER INSERT ON health_records BEGIN
  INSERT OR REPLACE INTO health_index_changes(reference) SELECT NEW.reference WHERE NEW.record_kind NOT IN ('day','activity_summary');
  INSERT OR REPLACE INTO health_index_changes(reference,calendar_date)
    SELECT 'health:day/' || NEW.calendar_date, NEW.calendar_date WHERE NEW.record_kind IN ('day','activity_summary','workout','sleep');
  INSERT OR REPLACE INTO health_index_changes(reference) SELECT 'health:sleep-night/' || NEW.calendar_date WHERE NEW.record_kind='sleep';
END;
CREATE TRIGGER IF NOT EXISTS health_record_delete AFTER DELETE ON health_records BEGIN
  DELETE FROM health_search WHERE rowid=OLD.rowid;
  INSERT OR REPLACE INTO health_index_changes(reference) SELECT OLD.reference WHERE OLD.record_kind NOT IN ('day','activity_summary');
  INSERT OR REPLACE INTO health_index_changes(reference,calendar_date)
    SELECT 'health:day/' || OLD.calendar_date, OLD.calendar_date WHERE OLD.record_kind IN ('day','activity_summary','workout','sleep');
  INSERT OR REPLACE INTO health_index_changes(reference) SELECT 'health:sleep-night/' || OLD.calendar_date WHERE OLD.record_kind='sleep';
END;
CREATE TRIGGER IF NOT EXISTS health_record_update AFTER UPDATE ON health_records BEGIN
  INSERT INTO health_index_changes(reference) SELECT NEW.reference WHERE NEW.record_kind NOT IN ('day','activity_summary')
    ON CONFLICT(reference) DO UPDATE SET revision=excluded.revision;
  INSERT INTO health_index_changes(reference,calendar_date)
    SELECT 'health:day/' || NEW.calendar_date, NEW.calendar_date WHERE NEW.record_kind IN ('day','activity_summary','workout','sleep')
    ON CONFLICT(reference) DO UPDATE SET revision=excluded.revision;
  INSERT INTO health_index_changes(reference,calendar_date)
    SELECT 'health:day/' || OLD.calendar_date, OLD.calendar_date WHERE OLD.calendar_date != NEW.calendar_date AND OLD.record_kind IN ('workout','sleep')
    ON CONFLICT(reference) DO UPDATE SET revision=excluded.revision;
  INSERT INTO health_index_changes(reference) SELECT 'health:sleep-night/' || NEW.calendar_date WHERE NEW.record_kind='sleep'
    ON CONFLICT(reference) DO UPDATE SET revision=excluded.revision;
  INSERT INTO health_index_changes(reference) SELECT 'health:sleep-night/' || OLD.calendar_date WHERE OLD.record_kind='sleep' AND OLD.calendar_date != NEW.calendar_date
    ON CONFLICT(reference) DO UPDATE SET revision=excluded.revision;
END;

CREATE TABLE IF NOT EXISTS health_imports (
  name TEXT PRIMARY KEY,
  import_kind TEXT NOT NULL DEFAULT '',
  source_path TEXT NOT NULL DEFAULT '',
  content_digest TEXT NOT NULL DEFAULT '',
  imported_at TEXT NOT NULL DEFAULT '',
  records_added INTEGER NOT NULL DEFAULT 0,
  records_updated INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS health_update_completion (
  singleton INTEGER PRIMARY KEY,
  completed_time TEXT NOT NULL
);
`

// healthRecordKind identifies one typed protobuf record category in health_records.
type healthRecordKind string

const (
	healthRecordKindWorkout         healthRecordKind = "workout"
	healthRecordKindSleepSession    healthRecordKind = "sleep"
	healthRecordKindDailyMetrics    healthRecordKind = "day"
	healthRecordKindCorrelation     healthRecordKind = "correlation"
	healthRecordKindActivitySummary healthRecordKind = "activity_summary"
	healthRecordKindECG             healthRecordKind = "ecg"
	healthRecordKindAudiogram       healthRecordKind = "audiogram"
	healthRecordKindClinical        healthRecordKind = "clinical"

	// Derived canonical reference prefixes resolved dynamically on open/index.
	healthReferencePrefixSleepNight = "health:sleep-night/"
	healthReferencePrefixEvent      = "health:event/"

	healthImportBinaryProtobufFileName = "import.pb"
	healthImportPrototextFileName      = "import.txtpb"
	healthImportJSONFileName           = "import.json"
)

var healthCalendarDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// healthImportStatistics summarizes one import or replay operation.
type healthImportStatistics struct {
	samplesAdded           uint64
	workoutsAdded          uint64
	workoutsUpdated        uint64
	workoutsDeduplicated   uint64
	sleepStagesAdded       uint64
	dailyMetricsAdded      uint64
	dailyMetricsUpdated    uint64
	correlationsAdded      uint64
	activitySummariesAdded uint64
	ecgsAdded              uint64
	audiogramsAdded        uint64
	clinicalRecordsAdded   uint64
	filesProcessed         uint64
	filesSkipped           uint64
	recordsRemoved         uint64
}

func (s healthImportStatistics) totalAdded() uint64 {
	return s.samplesAdded + s.workoutsAdded + s.sleepStagesAdded +
		s.dailyMetricsAdded + s.correlationsAdded + s.activitySummariesAdded +
		s.ecgsAdded + s.audiogramsAdded + s.clinicalRecordsAdded
}

func (s healthImportStatistics) totalUpdated() uint64 {
	return s.workoutsUpdated + s.dailyMetricsUpdated
}

func (s *healthImportStatistics) merge(other healthImportStatistics) {
	s.samplesAdded += other.samplesAdded
	s.workoutsAdded += other.workoutsAdded
	s.workoutsUpdated += other.workoutsUpdated
	s.workoutsDeduplicated += other.workoutsDeduplicated
	s.sleepStagesAdded += other.sleepStagesAdded
	s.dailyMetricsAdded += other.dailyMetricsAdded
	s.dailyMetricsUpdated += other.dailyMetricsUpdated
	s.correlationsAdded += other.correlationsAdded
	s.activitySummariesAdded += other.activitySummariesAdded
	s.ecgsAdded += other.ecgsAdded
	s.audiogramsAdded += other.audiogramsAdded
	s.clinicalRecordsAdded += other.clinicalRecordsAdded
	s.filesProcessed += other.filesProcessed
	s.filesSkipped += other.filesSkipped
	s.recordsRemoved += other.recordsRemoved
}

func ensureHealthArchiveSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, healthArchiveSchema)
	return err
}

func healthRecordReference(kind healthRecordKind, identifier string) string {
	return "health:" + string(kind) + "/" + strings.ToLower(strings.TrimSpace(identifier))
}

func healthSleepNightReference(calendarDate string) string {
	return healthReferencePrefixSleepNight + strings.TrimSpace(calendarDate)
}

func deterministicHealthHash(parts ...string) string {
	hasher := sha256.New()
	for _, part := range parts {
		_, _ = hasher.Write([]byte(part))
		_, _ = hasher.Write([]byte{0})
	}
	return hex.EncodeToString(hasher.Sum(nil))[:24]
}

// normalizeHealthSampleForStorage converts equivalent Apple Health XML and
// live HealthKit units, number formats, and category value names into one
// canonical representation before hashing and storing so importing both never
// duplicates samples or sums mixed units.
func normalizeHealthSampleForStorage(sample *contract.HealthSample) (unit, rawValue string, numericValue sql.NullFloat64) {
	unit = strings.TrimSpace(sample.GetUnit())
	rawValue = strings.TrimSpace(sample.GetRawValue())
	if sample.NumericValue != nil && !math.IsNaN(sample.GetNumericValue()) && !math.IsInf(sample.GetNumericValue(), 0) {
		numericValue = sql.NullFloat64{Float64: sample.GetNumericValue(), Valid: true}
	} else if parsed, err := strconv.ParseFloat(rawValue, 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) {
		numericValue = sql.NullFloat64{Float64: parsed, Valid: true}
	}

	hkType := strings.TrimSpace(sample.GetHealthkitTypeIdentifier())
	if numericValue.Valid {
		val := numericValue.Float64
		switch unit {
		case "km":
			val *= 1000
			unit = "m"
		case "mi":
			val *= 1609.344
			unit = "m"
		case "cm":
			if hkType != "HKQuantityTypeIdentifierRunningVerticalOscillation" {
				val /= 100
				unit = "m"
			}
		case "Cal":
			unit = "kcal"
		case "kJ":
			val /= 4.184
			unit = "kcal"
		case "lb":
			val *= 0.45359237
			unit = "kg"
		case "degF":
			val = (val - 32) * 5 / 9
			unit = "degC"
		case "hr":
			val *= 60
			unit = "min"
		case "s":
			if hkType == "HKQuantityTypeIdentifierAppleExerciseTime" ||
				hkType == "HKQuantityTypeIdentifierAppleMoveTime" ||
				hkType == "HKQuantityTypeIdentifierAppleStandTime" ||
				hkType == "HKQuantityTypeIdentifierTimeInDaylight" {
				val /= 60
				unit = "min"
			}
		}
		numericValue = sql.NullFloat64{Float64: val, Valid: true}
		if math.Trunc(val) == val && math.Abs(val) < 1e15 {
			rawValue = strconv.FormatInt(int64(val), 10)
		} else {
			rawValue = strconv.FormatFloat(val, 'g', 6, 64)
		}
	} else if strings.HasPrefix(hkType, "HKCategoryTypeIdentifier") {
		rawValue = canonicalHealthCategoryValue(rawValue)
	}
	return unit, rawValue, numericValue
}

func canonicalHealthCategoryValue(raw string) string {
	switch raw {
	case "HKCategoryValueAppleStandHourStood":
		return "stood"
	case "HKCategoryValueAppleStandHourIdle":
		return "idle"
	case "HKCategoryValueNotApplicable", "notApplicable":
		return "recorded"
	case "HKCategoryValueLowCardioFitnessEventLowFitness":
		return "lowFitness"
	case "HKCategoryValueEnvironmentalAudioExposureEventMomentaryLimit":
		return "momentaryLimit"
	case "HKCategoryValueHeadphoneAudioExposureEventSevenDayLimit":
		return "sevenDayLimit"
	case "HKCategoryValuePresencePresent":
		return "present"
	case "HKCategoryValuePresenceNotPresent":
		return "notPresent"
	case "HKCategoryValueSeverityUnspecified":
		return "unspecified"
	case "HKCategoryValueSeverityNotPresent":
		return "notPresent"
	case "HKCategoryValueSeverityMild":
		return "mild"
	case "HKCategoryValueSeverityModerate":
		return "moderate"
	case "HKCategoryValueSeveritySevere":
		return "severe"
	default:
		return raw
	}
}

func healthSampleContentHashNormalized(sample *contract.HealthSample, unit, rawValue string) string {
	return deterministicHealthHash(
		strings.TrimSpace(sample.GetHealthkitTypeIdentifier()),
		formatUnixForHash(sample.GetStartTime()),
		formatUnixForHash(sample.GetEndTime()),
		unit,
		rawValue,
		strings.TrimSpace(sample.GetSourceName()),
	)
}

// Match XML sleep stages, which have no HealthKit UUID, against device exports.
func healthSleepSessionCanonicalID(session *contract.HealthSleepSession) string {
	return deterministicHealthHash(
		"sleep",
		formatUnixForHash(session.GetStartTime()),
		formatUnixForHash(session.GetEndTime()),
		session.GetSleepStage().String(),
		session.GetSourceName(),
	)
}

func formatUnixForHash(ts *timestamppb.Timestamp) string {
	if ts == nil {
		return "0"
	}
	return fmt.Sprintf("%d.%09d", ts.GetSeconds(), ts.GetNanos())
}

type serializedMetadataPair struct {
	Key   string `json:"k"`
	Value string `json:"v"`
}

func canonicalMetadataJSON(entries []*contract.HealthMetadataEntry) string {
	if len(entries) == 0 {
		return ""
	}
	pairs := make([]serializedMetadataPair, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		key := strings.TrimSpace(entry.GetKey())
		if key == "" {
			continue
		}
		pairs = append(pairs, serializedMetadataPair{
			Key:   key,
			Value: strings.TrimSpace(entry.GetValue()),
		})
	}
	if len(pairs) == 0 {
		return ""
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].Key != pairs[j].Key {
			return pairs[i].Key < pairs[j].Key
		}
		return pairs[i].Value < pairs[j].Value
	})
	encoded, err := json.Marshal(pairs)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func parseMetadataJSON(raw string) []*contract.HealthMetadataEntry {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var pairs []serializedMetadataPair
	if err := json.Unmarshal([]byte(trimmed), &pairs); err != nil {
		return nil
	}
	entries := make([]*contract.HealthMetadataEntry, 0, len(pairs))
	for _, pair := range pairs {
		entries = append(entries, &contract.HealthMetadataEntry{Key: pair.Key, Value: pair.Value})
	}
	return entries
}

// UTC is a valid observation, including when the Mac is in another zone.
func localCalendarDateForUnixAndOffset(unixSeconds int64, utcOffsetSeconds int32) string {
	return time.Unix(unixSeconds, 0).In(time.FixedZone("", int(utcOffsetSeconds))).Format(time.DateOnly)
}

// parseAppleHealthTimestamp parses Apple Health export.xml / ECG CSV timestamps
// such as "2025-07-14 08:23:11 +0200" or RFC 3339 strings, preserving the exact
// UTC offset and local calendar date.
func parseAppleHealthTimestamp(raw string) (parsed time.Time, utcOffsetSeconds int32, calendarDate string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, 0, "", false
	}
	layouts := []string{
		"2006-01-02 15:04:05 -0700",
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05-0700",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		t, err := time.Parse(layout, trimmed)
		if err == nil {
			_, offset := t.Zone()
			return t, int32(offset), t.Format("2006-01-02"), true
		}
	}
	return time.Time{}, 0, "", false
}

// storedHealthRecord is one typed row read back from health_records.
type storedHealthRecord struct {
	reference        string
	kind             healthRecordKind
	startUnix        int64
	endUnix          int64
	utcOffsetSeconds int32
	calendarDate     string
	record           proto.Message
	deviceName       string
	sourceProvenance string
}

type sqlQueryRunner interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func unmarshalHealthRecordProto(kind healthRecordKind, encoded []byte, reference string) (proto.Message, error) {
	var msg proto.Message
	switch kind {
	case healthRecordKindWorkout:
		msg = &contract.HealthWorkout{}
	case healthRecordKindSleepSession:
		msg = &contract.HealthSleepSession{}
	case healthRecordKindDailyMetrics:
		msg = &contract.HealthDailyMetrics{}
	case healthRecordKindCorrelation:
		msg = &contract.HealthCorrelation{}
	case healthRecordKindActivitySummary:
		msg = &contract.HealthActivitySummary{}
	case healthRecordKindECG:
		msg = &contract.HealthElectrocardiogram{}
	case healthRecordKindAudiogram:
		msg = &contract.HealthAudiogram{}
	case healthRecordKindClinical:
		msg = &contract.HealthClinicalRecord{}
	default:
		return nil, fmt.Errorf("health record %s has unknown kind %q", reference, kind)
	}
	if err := proto.Unmarshal(encoded, msg); err != nil {
		return nil, fmt.Errorf("decode health record %s: %w", reference, err)
	}
	return msg, nil
}

func readStoredHealthRecords(ctx context.Context, runner sqlQueryRunner, whereClause string, arguments ...any) ([]storedHealthRecord, error) {
	rows, err := runner.QueryContext(ctx,
		"SELECT reference, record_kind, start_unix, end_unix, utc_offset_seconds, calendar_date, record, device_name, source_provenance FROM health_records "+whereClause,
		arguments...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var records []storedHealthRecord
	for rows.Next() {
		var stored storedHealthRecord
		var kind string
		var encoded []byte
		if err := rows.Scan(
			&stored.reference,
			&kind,
			&stored.startUnix,
			&stored.endUnix,
			&stored.utcOffsetSeconds,
			&stored.calendarDate,
			&encoded,
			&stored.deviceName,
			&stored.sourceProvenance,
		); err != nil {
			return nil, err
		}
		stored.kind = healthRecordKind(kind)
		msg, err := unmarshalHealthRecordProto(stored.kind, encoded, stored.reference)
		if err != nil {
			return nil, err
		}
		stored.record = msg
		records = append(records, stored)
	}
	return records, rows.Err()
}

func upsertStoredHealthRecord(
	ctx context.Context,
	runner sqlQueryRunner,
	reference string,
	kind healthRecordKind,
	startUnix int64,
	endUnix int64,
	utcOffsetSeconds int32,
	calendarDate string,
	record proto.Message,
	deviceName string,
	exportedAt string,
	sourceProvenance string,
) (added bool, changed bool, err error) {
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(record)
	if err != nil {
		return false, false, err
	}
	var previousEncoded []byte
	scanErr := runner.QueryRowContext(ctx, "SELECT record FROM health_records WHERE reference=?", reference).Scan(&previousEncoded)
	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		added = true
	case scanErr != nil:
		return false, false, scanErr
	default:
		previous, unmarshalErr := unmarshalHealthRecordProto(kind, previousEncoded, reference)
		if unmarshalErr != nil {
			return false, false, unmarshalErr
		}
		if !proto.Equal(previous, record) {
			changed = true
		}
	}
	if !added && !changed {
		return false, false, nil
	}
	var rowID int64
	if err := runner.QueryRowContext(ctx, `
		INSERT INTO health_records(reference, record_kind, start_unix, end_unix, utc_offset_seconds, calendar_date, record, device_name, exported_at, source_provenance)
		VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(reference) DO UPDATE SET
			start_unix=excluded.start_unix,
			end_unix=excluded.end_unix,
			utc_offset_seconds=excluded.utc_offset_seconds,
			calendar_date=excluded.calendar_date,
			record=excluded.record,
			device_name=CASE WHEN excluded.device_name != '' THEN excluded.device_name ELSE health_records.device_name END,
			exported_at=CASE WHEN excluded.exported_at != '' THEN excluded.exported_at ELSE health_records.exported_at END,
			source_provenance=CASE WHEN excluded.source_provenance != '' THEN excluded.source_provenance ELSE health_records.source_provenance END RETURNING rowid`,
		reference, string(kind), startUnix, endUnix, utcOffsetSeconds, calendarDate, encoded, deviceName, exportedAt, sourceProvenance).Scan(&rowID); err != nil {
		return false, false, err
	}
	if _, err := runner.ExecContext(ctx, "INSERT OR REPLACE INTO health_search(rowid, reference, body) VALUES(?,?,?)", rowID, reference, healthRecordSearchableText(record)); err != nil {
		return false, false, err
	}
	return added, changed, nil
}

// Titles are derived from the archived workout. A change to their wording
// also changes the daily summaries in the unified index, even on a quiet day.
func refreshWorkoutSearchText(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
        SELECT r.rowid, r.record, s.body FROM health_records r
        JOIN health_search s ON s.rowid=r.rowid WHERE r.record_kind='workout'
    `)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type workoutSearchChange struct {
		rowID int64
		body  string
	}
	var changes []workoutSearchChange
	for rows.Next() {
		var rowID int64
		var encoded []byte
		var body string
		if err := rows.Scan(&rowID, &encoded, &body); err != nil {
			return err
		}
		var workout contract.HealthWorkout
		if err := proto.Unmarshal(encoded, &workout); err != nil {
			return err
		}
		if text := healthRecordSearchableText(&workout); text != body {
			changes = append(changes, workoutSearchChange{rowID, text})
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(changes) == 0 {
		return nil
	}
	for _, change := range changes {
		if _, err := tx.ExecContext(ctx, "UPDATE health_search SET body=? WHERE rowid=?", change.body, change.rowID); err != nil {
			return err
		}
	}
	// Regenerate the search projection once. The sample archive and mobile
	// positions are unchanged.
	if _, err := tx.ExecContext(ctx, "UPDATE archive_index_origin SET identifier=hex(randomblob(16))"); err != nil {
		return err
	}
	return tx.Commit()
}

func insertHealthSampleRow(ctx context.Context, stmt *sql.Stmt, sample *contract.HealthSample, importOrigin string) (bool, error) {
	if sample == nil || strings.TrimSpace(sample.GetHealthkitTypeIdentifier()) == "" {
		return false, nil
	}
	startUnix := int64(0)
	if sample.GetStartTime() != nil {
		startUnix = sample.GetStartTime().GetSeconds()
	}
	endUnix := startUnix
	if sample.GetEndTime() != nil {
		endUnix = sample.GetEndTime().GetSeconds()
	}
	creationUnix := int64(0)
	if sample.GetCreationTime() != nil {
		creationUnix = sample.GetCreationTime().GetSeconds()
	}
	calendarDate := strings.TrimSpace(sample.GetCalendarDate())
	if calendarDate == "" && startUnix > 0 {
		calendarDate = localCalendarDateForUnixAndOffset(startUnix, sample.GetUtcOffsetSeconds())
	}
	unit, rawValue, numericValue := normalizeHealthSampleForStorage(sample)
	hash := healthSampleContentHashNormalized(sample, unit, rawValue)
	result, err := stmt.ExecContext(ctx,
		hash,
		strings.TrimSpace(sample.GetHealthkitSampleUuid()),
		strings.TrimSpace(sample.GetHealthkitTypeIdentifier()),
		calendarDate,
		startUnix,
		endUnix,
		creationUnix,
		sample.GetUtcOffsetSeconds(),
		unit,
		rawValue,
		numericValue,
		strings.TrimSpace(sample.GetSourceName()),
		strings.TrimSpace(sample.GetSourceVersion()),
		strings.TrimSpace(sample.GetDevice()),
		canonicalMetadataJSON(sample.GetMetadataEntries()),
		importOrigin,
		sample.GetUtcOffsetFromDeviceTimeZone(),
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

const insertHealthSampleSQL = `
INSERT INTO health_samples(
  content_hash, sample_uuid, healthkit_type, calendar_date,
  start_unix, end_unix, creation_unix, utc_offset_seconds,
  unit, raw_value, numeric_value,
  source_name, source_version, device, metadata_json, import_origin, utc_offset_from_device_time_zone
)
SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?
WHERE NOT EXISTS (SELECT 1 FROM health_deleted_uuids WHERE sample_uuid=?2)
ON CONFLICT DO NOTHING`

// Recompute just the metric/day pairs changed in this transaction. This
// also handles deletion of a day's minimum, maximum or final reading.
func refreshDailyHealthSamples(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
    DELETE FROM health_daily_samples WHERE (calendar_date, healthkit_type) IN health_changed_metrics;
    INSERT INTO health_daily_samples
      SELECT s.calendar_date, s.healthkit_type, max(s.unit), count(*), sum(s.numeric_value),
        avg(s.numeric_value), min(s.numeric_value), max(s.numeric_value),
        sum(max(s.end_unix - s.start_unix, 0)), max(s.start_unix)
      FROM health_changed_metrics d CROSS JOIN health_samples s
      WHERE s.healthkit_type=d.healthkit_type AND s.calendar_date=d.calendar_date
      GROUP BY d.calendar_date,d.healthkit_type;
    INSERT OR REPLACE INTO health_index_changes(reference, calendar_date)
      SELECT DISTINCT 'health:day/' || calendar_date, calendar_date FROM health_changed_metrics;
    DELETE FROM health_changed_metrics;`)
	return err
}

func recordHealthUpdateCompletion(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx,
		"INSERT INTO health_update_completion VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET completed_time=excluded.completed_time",
		prototext.Format(timestamppb.Now()))
	return err
}

func recordAppliedHealthImport(
	ctx context.Context,
	runner sqlQueryRunner,
	name string,
	importKind string,
	sourcePath string,
	contentDigest string,
	added uint64,
	updated uint64,
) error {
	_, err := runner.ExecContext(ctx, `
		INSERT INTO health_imports(name, import_kind, source_path, content_digest, imported_at, records_added, records_updated)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET
			import_kind=excluded.import_kind,
			source_path=excluded.source_path,
			content_digest=excluded.content_digest,
			imported_at=excluded.imported_at,
			records_added=excluded.records_added,
			records_updated=excluded.records_updated`,
		name, importKind, sourcePath, contentDigest, time.Now().UTC().Format(time.RFC3339), int64(added), int64(updated))
	return err
}

func healthImportWasApplied(ctx context.Context, runner interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, name string) (bool, error) {
	var applied int
	err := runner.QueryRowContext(ctx, "SELECT 1 FROM health_imports WHERE name=?", name).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func healthImportDigestAlreadyApplied(ctx context.Context, runner interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, importKind string, contentDigest string) (bool, error) {
	if strings.TrimSpace(contentDigest) == "" {
		return false, nil
	}
	var applied int
	err := runner.QueryRowContext(ctx,
		"SELECT 1 FROM health_imports WHERE import_kind=? AND content_digest=? LIMIT 1",
		importKind, contentDigest).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
