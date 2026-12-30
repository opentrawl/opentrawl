// Package location archives multi-source location points and place visits
// (iPhone passive CoreLocation, high-rate Filming Walk tracks, imported
// Dawarich history, and GPX tracks) into one local SQLite archive and emits
// bounded daily summaries and visits into the unified OpenTrawl search index.
package location

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/location/proto/trawl/location"
	"github.com/opentrawl/opentrawl/trawlkit"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const locationArchiveSchema = trawlkit.ArchiveIndexChangesSchema + `
CREATE TABLE IF NOT EXISTS location_points (
  content_hash TEXT PRIMARY KEY,
  recorded_unix INTEGER NOT NULL,
  recorded_nanos INTEGER NOT NULL DEFAULT 0,
  calendar_date TEXT NOT NULL,
  latitude_degrees REAL NOT NULL,
  longitude_degrees REAL NOT NULL,
  altitude_meters REAL,
  horizontal_accuracy_meters REAL,
  vertical_accuracy_meters REAL,
  speed_accuracy_meters_per_second REAL,
  course_accuracy_degrees REAL,
  ellipsoidal_altitude_meters REAL,
  floor_level INTEGER,
  is_simulated_by_software INTEGER,
  is_produced_by_accessory INTEGER,
  track_segment_identifier TEXT NOT NULL DEFAULT '',
  speed_meters_per_second REAL,
  course_degrees REAL,
  capture_mode TEXT NOT NULL,
  source_name TEXT NOT NULL DEFAULT '',
  motion_activity TEXT NOT NULL DEFAULT '',
  battery_level REAL,
  locality TEXT NOT NULL DEFAULT '',
  country TEXT NOT NULL DEFAULT '',
  place_name TEXT NOT NULL DEFAULT '',
  device_name TEXT NOT NULL DEFAULT '',
  import_origin TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_location_points_recorded_unix ON location_points(recorded_unix ASC, recorded_nanos ASC);
CREATE INDEX IF NOT EXISTS idx_location_points_calendar_date ON location_points(calendar_date DESC, recorded_unix ASC);
CREATE INDEX IF NOT EXISTS idx_location_points_capture_mode_recorded ON location_points(capture_mode, recorded_unix DESC);

CREATE TABLE IF NOT EXISTS location_visits (
  visit_key TEXT PRIMARY KEY,
  visit_identifier TEXT NOT NULL DEFAULT '',
  arrival_unix INTEGER NOT NULL,
  departure_unix INTEGER NOT NULL DEFAULT 0,
  calendar_date TEXT NOT NULL,
  latitude_degrees REAL NOT NULL,
  longitude_degrees REAL NOT NULL,
  horizontal_accuracy_meters REAL,
  place_name TEXT NOT NULL DEFAULT '',
  locality TEXT NOT NULL DEFAULT '',
  country TEXT NOT NULL DEFAULT '',
  source_name TEXT NOT NULL DEFAULT '',
  device_name TEXT NOT NULL DEFAULT '',
  record BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_location_visits_arrival ON location_visits(arrival_unix DESC);
CREATE INDEX IF NOT EXISTS idx_location_visits_calendar_date ON location_visits(calendar_date DESC, arrival_unix DESC);

CREATE TABLE IF NOT EXISTS location_visit_reports (
  report_key TEXT PRIMARY KEY,
  visit_key TEXT NOT NULL REFERENCES location_visits(visit_key)
);

CREATE TABLE IF NOT EXISTS location_day_counts AS
  SELECT calendar_date, sum(points) AS point_count, sum(visits) AS visit_count FROM (
    SELECT calendar_date, count(*) AS points, 0 AS visits FROM location_points GROUP BY calendar_date
    UNION ALL
    SELECT calendar_date, 0, count(*) FROM location_visits GROUP BY calendar_date
  ) GROUP BY calendar_date;
CREATE UNIQUE INDEX IF NOT EXISTS idx_location_day_counts ON location_day_counts(calendar_date);

CREATE VIRTUAL TABLE IF NOT EXISTS location_search USING fts5(reference UNINDEXED, body);

CREATE TABLE IF NOT EXISTS location_imports (
  name TEXT PRIMARY KEY,
  import_kind TEXT NOT NULL DEFAULT '',
  source_path TEXT NOT NULL DEFAULT '',
  content_digest TEXT NOT NULL DEFAULT '',
  imported_at TEXT NOT NULL DEFAULT '',
  points_added INTEGER NOT NULL DEFAULT 0,
  visits_added INTEGER NOT NULL DEFAULT 0,
  visits_updated INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS location_update_completion (
  singleton INTEGER PRIMARY KEY,
  completed_time TEXT NOT NULL
);
`

// locationCaptureModeKey is the canonical stored string for LocationCaptureMode.
type locationCaptureModeKey string

const (
	locationCaptureModeKeyUnspecified locationCaptureModeKey = "unspecified"
	locationCaptureModeKeyPassive     locationCaptureModeKey = "passive"
	locationCaptureModeKeyFilmingWalk locationCaptureModeKey = "filming_walk"
	locationCaptureModeKeyDawarich    locationCaptureModeKey = "dawarich"
	locationCaptureModeKeyGPX         locationCaptureModeKey = "gpx"

	locationReferencePrefixDay   = "location:day/"
	locationReferencePrefixVisit = "location:visit/"

	locationImportBinaryProtobufFileName = "import.pb"
	locationImportPrototextFileName      = "import.txtpb"
	locationImportJSONFileName           = "import.json"

	// CoreLocation represents unknown arrival/departure with Date.distantPast
	// (year 0001) and Date.distantFuture (year 4001).
	locationMaxReasonableUnixSeconds = 32503680000 // 3000-01-01T00:00:00Z
	locationMinReasonableUnixSeconds = 1           // > 1970-01-01T00:00:00Z
)

var (
	locationCalendarDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	locationVisitKeySanitizer   = regexp.MustCompile(`[^a-z0-9._-]+`)
)

// locationImportStatistics summarizes one import or batch replay operation.
type locationImportStatistics struct {
	pointsAdded    uint64
	pointsSkipped  uint64
	visitsAdded    uint64
	visitsUpdated  uint64
	filesProcessed uint64
	filesSkipped   uint64
}

func (s locationImportStatistics) totalAdded() uint64 {
	return s.pointsAdded + s.visitsAdded
}

func (s locationImportStatistics) totalUpdated() uint64 {
	return s.visitsUpdated
}

func (s *locationImportStatistics) merge(other locationImportStatistics) {
	s.pointsAdded += other.pointsAdded
	s.pointsSkipped += other.pointsSkipped
	s.visitsAdded += other.visitsAdded
	s.visitsUpdated += other.visitsUpdated
	s.filesProcessed += other.filesProcessed
	s.filesSkipped += other.filesSkipped
}

// storedLocationPoint is one typed point row read back from location_points.
type storedLocationPoint struct {
	contentHash                  string
	recordedUnix                 int64
	recordedNanos                int32
	calendarDate                 string
	latitudeDegrees              float64
	longitudeDegrees             float64
	altitudeMeters               sql.NullFloat64
	horizontalAccuracyMeters     sql.NullFloat64
	verticalAccuracyMeters       sql.NullFloat64
	speedAccuracyMetersPerSecond sql.NullFloat64
	courseAccuracyDegrees        sql.NullFloat64
	ellipsoidalAltitudeMeters    sql.NullFloat64
	floorLevel                   sql.NullInt64
	isSimulatedBySoftware        sql.NullBool
	isProducedByAccessory        sql.NullBool
	trackSegmentIdentifier       string
	speedMetersPerSecond         sql.NullFloat64
	courseDegrees                sql.NullFloat64
	captureMode                  locationCaptureModeKey
	sourceName                   string
	motionActivity               string
	batteryLevel                 sql.NullFloat64
	locality                     string
	country                      string
	placeName                    string
	deviceName                   string
}

func (p storedLocationPoint) recordedTimeUTC() time.Time {
	return time.Unix(p.recordedUnix, int64(p.recordedNanos)).UTC()
}

// storedLocationVisit is one typed visit row read back from location_visits.
type storedLocationVisit struct {
	visitKey                 string
	visitIdentifier          string
	arrivalUnix              int64
	departureUnix            int64
	calendarDate             string
	latitudeDegrees          float64
	longitudeDegrees         float64
	horizontalAccuracyMeters sql.NullFloat64
	placeName                string
	locality                 string
	country                  string
	sourceName               string
	deviceName               string
	visit                    *contract.LocationVisit
}

func (v storedLocationVisit) canonicalReference() string {
	return locationVisitReference(v.visitKey)
}

func (v storedLocationVisit) departureOnly() bool {
	return validLocationUnix(v.visit.GetArrivalAt()) == 0 && v.departureUnix > 0
}

func (v storedLocationVisit) hasCompletedDeparture() bool {
	return v.departureUnix > v.arrivalUnix && v.departureUnix < locationMaxReasonableUnixSeconds
}

type locationSQLQueryRunner interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func ensureLocationArchiveSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, locationArchiveSchema)
	return err
}

func locationDayReference(calendarDate string) string {
	return locationReferencePrefixDay + strings.TrimSpace(calendarDate)
}

const locationVisitByReportKey = `WHERE visit_key=coalesce(
    (SELECT visit_key FROM location_visit_reports WHERE report_key=?1), ?1
)`

func locationVisitReference(visitKey string) string {
	return locationReferencePrefixVisit + strings.ToLower(strings.TrimSpace(visitKey))
}

func locationCaptureModeToKey(mode contract.LocationCaptureMode) locationCaptureModeKey {
	switch mode {
	case contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_PASSIVE:
		return locationCaptureModeKeyPassive
	case contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_FILMING_WALK:
		return locationCaptureModeKeyFilmingWalk
	case contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_DAWARICH_IMPORT:
		return locationCaptureModeKeyDawarich
	case contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_GPX_IMPORT:
		return locationCaptureModeKeyGPX
	case contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_UNSPECIFIED:
		return locationCaptureModeKeyUnspecified
	default:
		return locationCaptureModeKeyUnspecified
	}
}

func parseLocationCaptureModeFilter(raw string) (locationCaptureModeKey, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case "passive":
		return locationCaptureModeKeyPassive, nil
	case "filming_walk", "filming-walk", "walk":
		return locationCaptureModeKeyFilmingWalk, nil
	case "dawarich", "dawarich_import":
		return locationCaptureModeKeyDawarich, nil
	case "gpx", "gpx_import":
		return locationCaptureModeKeyGPX, nil
	case "unspecified":
		return locationCaptureModeKeyUnspecified, nil
	default:
		return "", fmt.Errorf("unknown capture mode %q (expected passive, filming_walk, dawarich, or gpx)", raw)
	}
}

func locationCaptureModeDisplayName(mode locationCaptureModeKey) string {
	switch mode {
	case locationCaptureModeKeyPassive:
		return "Passive"
	case locationCaptureModeKeyFilmingWalk:
		return "Filming walk"
	case locationCaptureModeKeyDawarich:
		return "Dawarich"
	case locationCaptureModeKeyGPX:
		return "GPX"
	case locationCaptureModeKeyUnspecified:
		return "Unspecified"
	default:
		return string(mode)
	}
}

// locationCaptureModeTrackPriority breaks ties when two overlapping sources
// record a point at the same second with similar accuracy.
func locationCaptureModeTrackPriority(mode locationCaptureModeKey) int {
	switch mode {
	case locationCaptureModeKeyFilmingWalk:
		return 4
	case locationCaptureModeKeyGPX:
		return 3
	case locationCaptureModeKeyDawarich:
		return 2
	case locationCaptureModeKeyPassive:
		return 1
	default:
		return 0
	}
}

func deterministicLocationHash(parts ...string) string {
	hasher := sha256.New()
	for _, part := range parts {
		_, _ = hasher.Write([]byte(part))
		_, _ = hasher.Write([]byte{0})
	}
	return hex.EncodeToString(hasher.Sum(nil))[:24]
}

func formatCoordinateForHash(degrees float64) string {
	rounded := math.Round(degrees*1e6) / 1e6
	if rounded == 0 {
		rounded = 0 // avoid "-0.000000"
	}
	return strconv.FormatFloat(rounded, 'f', 6, 64)
}

// A redelivered fix can have different callback time, battery level or
// place labels. Only the source and its original measurements identify it.
func locationPointContentHash(point *contract.LocationPoint) (string, error) {
	fix := proto.CloneOf(point)
	fix.CallbackReceivedAt = nil
	// A new live session can begin with the last fix from the previous one.
	if fix.GetCaptureMode() == contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_PASSIVE {
		fix.TrackSegmentIdentifier = ""
	}
	fix.HasBatteryLevel = false
	fix.BatteryLevel = 0
	fix.PlaceName, fix.Locality, fix.Country = "", "", ""
	fix.SourceName = strings.TrimSpace(fix.SourceName)
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(fix)
	if err != nil {
		return "", err
	}
	return deterministicLocationHash("point", string(encoded)), nil
}

func locationVisitCanonicalKey(visit *contract.LocationVisit) string {
	if id := strings.TrimSpace(visit.GetVisitIdentifier()); id != "" {
		cleaned := locationVisitKeySanitizer.ReplaceAllString(strings.ToLower(id), "-")
		cleaned = strings.Trim(cleaned, "-")
		if cleaned != "" && len(cleaned) <= 96 {
			return cleaned
		}
		return deterministicLocationHash("visit-id", id)
	}
	arrivalUnix := validLocationUnix(visit.GetArrivalAt())
	if arrivalUnix == 0 {
		arrivalUnix = validLocationUnix(visit.GetDepartureAt())
	}
	return deterministicLocationHash(
		"visit",
		strconv.FormatInt(arrivalUnix, 10),
		formatCoordinateForHash(visit.GetLatitudeDegrees()),
		formatCoordinateForHash(visit.GetLongitudeDegrees()),
	)
}

func validLocationUnix(ts *timestamppb.Timestamp) int64 {
	if ts == nil || ts.CheckValid() != nil {
		return 0
	}
	sec := ts.GetSeconds()
	if sec < locationMinReasonableUnixSeconds || sec >= locationMaxReasonableUnixSeconds {
		return 0
	}
	return sec
}

func isValidLocationCoordinates(latitudeDegrees, longitudeDegrees float64) bool {
	if math.IsNaN(latitudeDegrees) || math.IsInf(latitudeDegrees, 0) {
		return false
	}
	if math.IsNaN(longitudeDegrees) || math.IsInf(longitudeDegrees, 0) {
		return false
	}
	if latitudeDegrees < -90 || latitudeDegrees > 90 {
		return false
	}
	if longitudeDegrees < -180 || longitudeDegrees > 180 {
		return false
	}
	return true
}

func isNullIslandCoordinate(latitudeDegrees, longitudeDegrees float64) bool {
	return math.Abs(latitudeDegrees) < 1e-7 && math.Abs(longitudeDegrees) < 1e-7
}

func isFiniteFloat64(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func validateLocationPointFields(point *contract.LocationPoint) error {
	if point == nil {
		return errors.New("location point is nil")
	}
	if point.GetRecordedAt() == nil || point.GetRecordedAt().CheckValid() != nil {
		return errors.New("recorded_at is required")
	}
	if validLocationUnix(point.GetRecordedAt()) == 0 {
		return errors.New("recorded_at must be a valid positive timestamp")
	}
	if received := point.GetCallbackReceivedAt(); received != nil && received.CheckValid() != nil {
		return errors.New("invalid point callback_received_at")
	}
	if !isValidLocationCoordinates(point.GetLatitudeDegrees(), point.GetLongitudeDegrees()) {
		return fmt.Errorf("coordinates out of bounds (%v, %v)", point.GetLatitudeDegrees(), point.GetLongitudeDegrees())
	}
	if !isFiniteFloat64(point.GetHorizontalAccuracyMeters()) || !isFiniteFloat64(point.GetVerticalAccuracyMeters()) ||
		!isFiniteFloat64(point.GetSpeedAccuracyMetersPerSecond()) || !isFiniteFloat64(point.GetCourseAccuracyDegrees()) {
		return errors.New("accuracy must be finite")
	}
	if (point.GetHasAltitude() && !isFiniteFloat64(point.GetAltitudeMeters())) || !isFiniteFloat64(point.GetEllipsoidalAltitudeMeters()) {
		return errors.New("altitudes must be finite")
	}
	if point.GetHasSpeed() && !isFiniteFloat64(point.GetSpeedMetersPerSecond()) {
		return errors.New("speed_meters_per_second must be finite")
	}
	if point.GetHasCourse() && !isFiniteFloat64(point.GetCourseDegrees()) {
		return errors.New("course_degrees must be finite")
	}
	if point.GetHasBatteryLevel() && !isFiniteFloat64(point.GetBatteryLevel()) {
		return errors.New("battery_level must be finite")
	}
	return nil
}

func validateLocationVisitFields(visit *contract.LocationVisit) error {
	if visit == nil {
		return errors.New("location visit is nil")
	}
	if received := visit.GetCallbackReceivedAt(); received != nil && received.CheckValid() != nil {
		return errors.New("invalid visit callback_received_at")
	}
	if !isValidLocationCoordinates(visit.GetLatitudeDegrees(), visit.GetLongitudeDegrees()) {
		return fmt.Errorf("visit coordinates out of bounds (%v, %v)", visit.GetLatitudeDegrees(), visit.GetLongitudeDegrees())
	}
	if !isFiniteFloat64(visit.GetHorizontalAccuracyMeters()) {
		return errors.New("visit horizontal_accuracy_meters must be finite")
	}
	if validLocationUnix(visit.GetArrivalAt()) == 0 && validLocationUnix(visit.GetDepartureAt()) == 0 {
		return errors.New("visit needs a valid arrival_at or departure_at timestamp")
	}
	return nil
}

// haversineDistanceMeters returns the great-circle distance in meters between
// two WGS84 coordinates.
func haversineDistanceMeters(lat1Deg, lon1Deg, lat2Deg, lon2Deg float64) float64 {
	const earthRadiusMeters = 6371000.0
	lat1 := lat1Deg * math.Pi / 180
	lat2 := lat2Deg * math.Pi / 180
	dLat := (lat2Deg - lat1Deg) * math.Pi / 180
	dLon := (lon2Deg - lon1Deg) * math.Pi / 180
	sinDLat := math.Sin(dLat / 2)
	sinDLon := math.Sin(dLon / 2)
	a := sinDLat*sinDLat + math.Cos(lat1)*math.Cos(lat2)*sinDLon*sinDLon
	if a > 1 {
		a = 1
	}
	return 2 * earthRadiusMeters * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

func calendarDateForUnixSeconds(unixSeconds int64) string {
	return time.Unix(unixSeconds, 0).In(time.Local).Format("2006-01-02")
}

const insertLocationPointSQL = `
INSERT INTO location_points(
  content_hash, recorded_unix, recorded_nanos, calendar_date,
  latitude_degrees, longitude_degrees, altitude_meters,
  horizontal_accuracy_meters, vertical_accuracy_meters,
  speed_meters_per_second, course_degrees,
  speed_accuracy_meters_per_second, course_accuracy_degrees,
  ellipsoidal_altitude_meters, floor_level, is_simulated_by_software,
  is_produced_by_accessory, track_segment_identifier,
  capture_mode, source_name, motion_activity, battery_level,
  locality, country, place_name, device_name, import_origin
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(content_hash) DO NOTHING`

func storedLocationPointFromProto(point *contract.LocationPoint) (storedLocationPoint, bool) {
	if err := validateLocationPointFields(point); err != nil {
		return storedLocationPoint{}, false
	}
	hash, err := locationPointContentHash(point)
	if err != nil {
		return storedLocationPoint{}, false
	}
	recordedUnix := point.GetRecordedAt().GetSeconds()
	battery := point.GetBatteryLevel()
	if battery > 1 && battery <= 100 {
		battery /= 100
	}
	return storedLocationPoint{
		contentHash:                  hash,
		recordedUnix:                 recordedUnix,
		recordedNanos:                point.GetRecordedAt().GetNanos(),
		calendarDate:                 calendarDateForUnixSeconds(recordedUnix),
		latitudeDegrees:              point.GetLatitudeDegrees(),
		longitudeDegrees:             point.GetLongitudeDegrees(),
		altitudeMeters:               sql.NullFloat64{Float64: point.GetAltitudeMeters(), Valid: point.GetHasAltitude()},
		horizontalAccuracyMeters:     sql.NullFloat64{Float64: point.GetHorizontalAccuracyMeters(), Valid: point.HorizontalAccuracyMeters != nil},
		verticalAccuracyMeters:       sql.NullFloat64{Float64: point.GetVerticalAccuracyMeters(), Valid: point.VerticalAccuracyMeters != nil},
		speedMetersPerSecond:         sql.NullFloat64{Float64: point.GetSpeedMetersPerSecond(), Valid: point.GetHasSpeed()},
		courseDegrees:                sql.NullFloat64{Float64: point.GetCourseDegrees(), Valid: point.GetHasCourse()},
		speedAccuracyMetersPerSecond: sql.NullFloat64{Float64: point.GetSpeedAccuracyMetersPerSecond(), Valid: point.SpeedAccuracyMetersPerSecond != nil},
		courseAccuracyDegrees:        sql.NullFloat64{Float64: point.GetCourseAccuracyDegrees(), Valid: point.CourseAccuracyDegrees != nil},
		ellipsoidalAltitudeMeters:    sql.NullFloat64{Float64: point.GetEllipsoidalAltitudeMeters(), Valid: point.EllipsoidalAltitudeMeters != nil},
		floorLevel:                   sql.NullInt64{Int64: point.GetFloorLevel(), Valid: point.FloorLevel != nil},
		isSimulatedBySoftware:        sql.NullBool{Bool: point.GetIsSimulatedBySoftware(), Valid: point.IsSimulatedBySoftware != nil},
		isProducedByAccessory:        sql.NullBool{Bool: point.GetIsProducedByAccessory(), Valid: point.IsProducedByAccessory != nil},
		trackSegmentIdentifier:       point.GetTrackSegmentIdentifier(),
		captureMode:                  locationCaptureModeToKey(point.GetCaptureMode()),
		sourceName:                   strings.TrimSpace(point.GetSourceName()),
		motionActivity:               strings.TrimSpace(point.GetMotionActivity()),
		batteryLevel:                 sql.NullFloat64{Float64: battery, Valid: point.GetHasBatteryLevel() && battery >= 0 && battery <= 1},
		locality:                     strings.TrimSpace(point.GetLocality()),
		country:                      strings.TrimSpace(point.GetCountry()),
		placeName:                    strings.TrimSpace(point.GetPlaceName()),
	}, true
}

func insertLocationPointRow(
	ctx context.Context,
	stmt *sql.Stmt,
	changedDates changedLocationDates,
	point *contract.LocationPoint,
	deviceName string,
	importOrigin string,
) (added bool, skipped bool, err error) {
	p, ok := storedLocationPointFromProto(point)
	if !ok {
		return false, true, nil
	}
	result, execErr := stmt.ExecContext(ctx,
		p.contentHash, p.recordedUnix, p.recordedNanos, p.calendarDate,
		p.latitudeDegrees, p.longitudeDegrees, p.altitudeMeters,
		p.horizontalAccuracyMeters, p.verticalAccuracyMeters,
		p.speedMetersPerSecond, p.courseDegrees,
		p.speedAccuracyMetersPerSecond, p.courseAccuracyDegrees,
		p.ellipsoidalAltitudeMeters, p.floorLevel, p.isSimulatedBySoftware,
		p.isProducedByAccessory, p.trackSegmentIdentifier,
		string(p.captureMode), p.sourceName, p.motionActivity, p.batteryLevel,
		p.locality, p.country, p.placeName, strings.TrimSpace(deviceName), strings.TrimSpace(importOrigin),
	)
	if execErr != nil {
		return false, false, execErr
	}
	affected, err := result.RowsAffected()
	if affected > 0 {
		changedDates[p.calendarDate] = struct{}{}
	}
	return affected > 0, false, err
}

// upsertLocationVisitRow stores or updates a LocationVisit, cleanly filling in
// departure_at and reverse-geocoded place details when a CLVisit finishes.
func upsertLocationVisitRow(
	ctx context.Context,
	runner *sql.Tx,
	changedDates changedLocationDates,
	incoming *contract.LocationVisit,
	deviceName string,
) (added bool, updated bool, err error) {
	if err := validateLocationVisitFields(incoming); err != nil {
		return false, false, nil
	}
	visitKey := locationVisitCanonicalKey(incoming)
	merged := proto.Clone(incoming).(*contract.LocationVisit)

	var previousEncoded []byte
	var previousDevice, previousDate string
	scanErr := runner.QueryRowContext(ctx,
		"SELECT record, device_name, calendar_date, visit_key FROM location_visits "+locationVisitByReportKey,
		visitKey,
	).Scan(&previousEncoded, &previousDevice, &previousDate, &visitKey)

	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		added = true
	case scanErr != nil:
		return false, false, scanErr
	default:
		previous := &contract.LocationVisit{}
		if err := proto.Unmarshal(previousEncoded, previous); err != nil {
			return false, false, fmt.Errorf("decode location visit %s: %w", visitKey, err)
		}
		merged = mergeLocationVisits(previous, incoming)
		if strings.TrimSpace(deviceName) == "" {
			deviceName = previousDevice
		}
		if proto.Equal(previous, merged) && deviceName == previousDevice {
			return false, false, nil
		}
		changedDates[previousDate] = struct{}{}
		updated = true
	}

	arrivalUnix := validLocationUnix(merged.GetArrivalAt())
	departureUnix := validLocationUnix(merged.GetDepartureAt())
	if arrivalUnix == 0 {
		arrivalUnix = departureUnix
	}
	calDate := calendarDateForUnixSeconds(arrivalUnix)
	hAcc := sql.NullFloat64{Float64: merged.GetHorizontalAccuracyMeters(), Valid: merged.HorizontalAccuracyMeters != nil}

	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(merged)
	if err != nil {
		return false, false, err
	}

	if _, err := runner.ExecContext(ctx, `
		INSERT INTO location_visits(
			visit_key, visit_identifier, arrival_unix, departure_unix, calendar_date,
			latitude_degrees, longitude_degrees, horizontal_accuracy_meters,
			place_name, locality, country, source_name, device_name, record
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(visit_key) DO UPDATE SET
			visit_identifier = CASE WHEN excluded.visit_identifier != '' THEN excluded.visit_identifier ELSE location_visits.visit_identifier END,
			arrival_unix = excluded.arrival_unix,
			departure_unix = excluded.departure_unix,
			calendar_date = excluded.calendar_date,
			latitude_degrees = excluded.latitude_degrees,
			longitude_degrees = excluded.longitude_degrees,
			horizontal_accuracy_meters = excluded.horizontal_accuracy_meters,
			place_name = excluded.place_name,
			locality = excluded.locality,
			country = excluded.country,
			source_name = excluded.source_name,
			device_name = CASE WHEN excluded.device_name != '' THEN excluded.device_name ELSE location_visits.device_name END,
			record = excluded.record`,
		visitKey,
		strings.TrimSpace(merged.GetVisitIdentifier()),
		arrivalUnix,
		departureUnix,
		calDate,
		merged.GetLatitudeDegrees(),
		merged.GetLongitudeDegrees(),
		hAcc,
		strings.TrimSpace(merged.GetPlaceName()),
		strings.TrimSpace(merged.GetLocality()),
		strings.TrimSpace(merged.GetCountry()),
		strings.TrimSpace(merged.GetSourceName()),
		strings.TrimSpace(deviceName),
		encoded,
	); err != nil {
		return false, false, err
	}

	changedDates[calDate] = struct{}{}
	ref := locationVisitReference(visitKey)
	if err := trawlkit.RecordArchiveIndexChange(ctx, runner, trawlkit.NewCanonicalArchiveRecordReference(ref), false); err != nil {
		return false, false, err
	}
	if _, err := runner.ExecContext(ctx, "DELETE FROM location_search WHERE reference=?", ref); err != nil {
		return false, false, err
	}
	stored := storedLocationVisit{
		visitKey:                 visitKey,
		visitIdentifier:          strings.TrimSpace(merged.GetVisitIdentifier()),
		arrivalUnix:              arrivalUnix,
		departureUnix:            departureUnix,
		calendarDate:             calDate,
		latitudeDegrees:          merged.GetLatitudeDegrees(),
		longitudeDegrees:         merged.GetLongitudeDegrees(),
		horizontalAccuracyMeters: hAcc,
		placeName:                strings.TrimSpace(merged.GetPlaceName()),
		locality:                 strings.TrimSpace(merged.GetLocality()),
		country:                  strings.TrimSpace(merged.GetCountry()),
		sourceName:               strings.TrimSpace(merged.GetSourceName()),
		deviceName:               strings.TrimSpace(deviceName),
		visit:                    merged,
	}
	if _, err := runner.ExecContext(ctx, "INSERT INTO location_search(reference, body) VALUES(?,?)", ref, locationVisitSearchableText(stored)); err != nil {
		return false, false, err
	}
	return added, updated, nil
}

func mergeLocationVisits(existing, incoming *contract.LocationVisit) *contract.LocationVisit {
	merged := proto.Clone(existing).(*contract.LocationVisit)
	if strings.TrimSpace(merged.GetVisitIdentifier()) == "" && strings.TrimSpace(incoming.GetVisitIdentifier()) != "" {
		merged.VisitIdentifier = strings.TrimSpace(incoming.GetVisitIdentifier())
	}
	inArr := validLocationUnix(incoming.GetArrivalAt())
	exArr := validLocationUnix(merged.GetArrivalAt())
	if inArr > 0 && (exArr == 0 || inArr < exArr) {
		merged.ArrivalAt = proto.Clone(incoming.GetArrivalAt()).(*timestamppb.Timestamp)
	}
	inDep := validLocationUnix(incoming.GetDepartureAt())
	exDep := validLocationUnix(merged.GetDepartureAt())
	if inDep > 0 && (exDep == 0 || inDep > exDep) {
		merged.DepartureAt = proto.Clone(incoming.GetDepartureAt()).(*timestamppb.Timestamp)
	}
	// Prefer coordinates with tighter horizontal accuracy when both are known.
	inAcc := incoming.GetHorizontalAccuracyMeters()
	exAcc := merged.GetHorizontalAccuracyMeters()
	if incoming.HorizontalAccuracyMeters != nil && inAcc >= 0 && (merged.HorizontalAccuracyMeters == nil || exAcc < 0 || inAcc < exAcc) {
		merged.LatitudeDegrees = incoming.GetLatitudeDegrees()
		merged.LongitudeDegrees = incoming.GetLongitudeDegrees()
		merged.HorizontalAccuracyMeters = proto.Float64(inAcc)
	}
	if strings.TrimSpace(incoming.GetPlaceName()) != "" {
		merged.PlaceName = strings.TrimSpace(incoming.GetPlaceName())
	}
	if strings.TrimSpace(incoming.GetLocality()) != "" {
		merged.Locality = strings.TrimSpace(incoming.GetLocality())
	}
	if strings.TrimSpace(incoming.GetCountry()) != "" {
		merged.Country = strings.TrimSpace(incoming.GetCountry())
	}
	if strings.TrimSpace(merged.GetSourceName()) == "" && strings.TrimSpace(incoming.GetSourceName()) != "" {
		merged.SourceName = strings.TrimSpace(incoming.GetSourceName())
	}
	return merged
}

func readStoredLocationVisits(ctx context.Context, runner locationSQLQueryRunner, whereClause string, arguments ...any) ([]storedLocationVisit, error) {
	rows, err := runner.QueryContext(ctx,
		`SELECT visit_key, visit_identifier, arrival_unix, departure_unix, calendar_date,
		        latitude_degrees, longitude_degrees, horizontal_accuracy_meters,
		        place_name, locality, country, source_name, device_name, record
		 FROM location_visits `+whereClause,
		arguments...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var visits []storedLocationVisit
	for rows.Next() {
		var item storedLocationVisit
		var encoded []byte
		if err := rows.Scan(
			&item.visitKey,
			&item.visitIdentifier,
			&item.arrivalUnix,
			&item.departureUnix,
			&item.calendarDate,
			&item.latitudeDegrees,
			&item.longitudeDegrees,
			&item.horizontalAccuracyMeters,
			&item.placeName,
			&item.locality,
			&item.country,
			&item.sourceName,
			&item.deviceName,
			&encoded,
		); err != nil {
			return nil, err
		}
		visitMsg := &contract.LocationVisit{}
		if len(encoded) > 0 {
			if err := proto.Unmarshal(encoded, visitMsg); err != nil {
				return nil, fmt.Errorf("decode location visit %s: %w", item.visitKey, err)
			}
		}
		item.visit = visitMsg
		visits = append(visits, item)
	}
	return visits, rows.Err()
}

func readStoredLocationPoints(ctx context.Context, runner locationSQLQueryRunner, whereClause string, arguments ...any) ([]storedLocationPoint, error) {
	rows, err := runner.QueryContext(ctx,
		`SELECT content_hash, recorded_unix, recorded_nanos, calendar_date,
		        latitude_degrees, longitude_degrees, altitude_meters,
		        horizontal_accuracy_meters, vertical_accuracy_meters,
		        speed_meters_per_second, course_degrees,
		        speed_accuracy_meters_per_second, course_accuracy_degrees,
		        ellipsoidal_altitude_meters, floor_level, is_simulated_by_software,
		        is_produced_by_accessory, track_segment_identifier,
		        capture_mode, source_name, motion_activity, battery_level,
		        locality, country, place_name, device_name
		 FROM location_points `+whereClause,
		arguments...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var points []storedLocationPoint
	for rows.Next() {
		var p storedLocationPoint
		var mode string
		if err := rows.Scan(
			&p.contentHash,
			&p.recordedUnix,
			&p.recordedNanos,
			&p.calendarDate,
			&p.latitudeDegrees,
			&p.longitudeDegrees,
			&p.altitudeMeters,
			&p.horizontalAccuracyMeters,
			&p.verticalAccuracyMeters,
			&p.speedMetersPerSecond,
			&p.courseDegrees,
			&p.speedAccuracyMetersPerSecond,
			&p.courseAccuracyDegrees,
			&p.ellipsoidalAltitudeMeters,
			&p.floorLevel,
			&p.isSimulatedBySoftware,
			&p.isProducedByAccessory,
			&p.trackSegmentIdentifier,
			&mode,
			&p.sourceName,
			&p.motionActivity,
			&p.batteryLevel,
			&p.locality,
			&p.country,
			&p.placeName,
			&p.deviceName,
		); err != nil {
			return nil, err
		}
		p.captureMode = locationCaptureModeKey(mode)
		points = append(points, p)
	}
	return points, rows.Err()
}

func recordLocationUpdateCompletion(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx,
		"INSERT INTO location_update_completion VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET completed_time=excluded.completed_time",
		prototext.Format(timestamppb.Now()))
	return err
}

func recordAppliedLocationImport(
	ctx context.Context,
	runner locationSQLQueryRunner,
	name string,
	importKind string,
	sourcePath string,
	contentDigest string,
	stats locationImportStatistics,
) error {
	_, err := runner.ExecContext(ctx, `
		INSERT INTO location_imports(name, import_kind, source_path, content_digest, imported_at, points_added, visits_added, visits_updated)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET
			import_kind=excluded.import_kind,
			source_path=excluded.source_path,
			content_digest=excluded.content_digest,
			imported_at=excluded.imported_at,
			points_added=excluded.points_added,
			visits_added=excluded.visits_added,
			visits_updated=excluded.visits_updated`,
		name, importKind, sourcePath, contentDigest, time.Now().UTC().Format(time.RFC3339),
		int64(stats.pointsAdded), int64(stats.visitsAdded), int64(stats.visitsUpdated))
	return err
}

func locationImportWasApplied(ctx context.Context, runner interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, name string) (bool, error) {
	var applied int
	err := runner.QueryRowContext(ctx, "SELECT 1 FROM location_imports WHERE name=?", name).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
