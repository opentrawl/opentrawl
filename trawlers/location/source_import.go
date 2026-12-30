package location

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/location/proto/trawl/location"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const locationImportTransactionBatchSize = 10000

type locationPointBatchWriter struct {
	ctx          context.Context
	db           *sql.DB
	tx           *sql.Tx
	stmt         *sql.Stmt
	pending      int
	changedDates changedLocationDates
	deviceName   string
	importOrigin string
	stats        locationImportStatistics
	report       func(phase string, done int64, message string)
	totalSeen    int64
}

func newLocationPointBatchWriter(
	ctx context.Context,
	db *sql.DB,
	deviceName string,
	importOrigin string,
	report func(phase string, done int64, message string),
) (*locationPointBatchWriter, error) {
	writer := &locationPointBatchWriter{
		ctx:          ctx,
		db:           db,
		deviceName:   deviceName,
		importOrigin: importOrigin,
		report:       report,
	}
	if err := writer.begin(); err != nil {
		return nil, err
	}
	return writer, nil
}

func (w *locationPointBatchWriter) begin() error {
	tx, err := w.db.BeginTx(w.ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(w.ctx, insertLocationPointSQL)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	w.changedDates = make(changedLocationDates)
	w.tx = tx
	w.stmt = stmt
	w.pending = 0
	return nil
}

func (w *locationPointBatchWriter) writePoint(point *contract.LocationPoint) error {
	added, skipped, err := insertLocationPointRow(w.ctx, w.stmt, w.changedDates, point, w.deviceName, w.importOrigin)
	if err != nil {
		return err
	}
	if added {
		w.stats.pointsAdded++
	}
	if skipped {
		w.stats.pointsSkipped++
	}
	w.pending++
	w.totalSeen++
	if w.pending >= locationImportTransactionBatchSize {
		if err := w.flush(); err != nil {
			return err
		}
		if err := w.begin(); err != nil {
			return err
		}
		if w.report != nil {
			w.report("importing", w.totalSeen, fmt.Sprintf("%d points read (%d added)", w.totalSeen, w.stats.pointsAdded))
		}
	}
	return nil
}

func (w *locationPointBatchWriter) flush() error {
	if w.stmt != nil {
		if err := w.stmt.Close(); err != nil {
			_ = w.tx.Rollback()
			w.stmt = nil
			w.tx = nil
			return err
		}
		w.stmt = nil
	}
	if w.tx != nil {
		if err := refreshLocationDailySearchIndex(w.ctx, w.tx, w.changedDates); err != nil {
			return err
		}
		err := w.tx.Commit()
		w.tx = nil
		if err != nil {
			return err
		}
	}
	w.pending = 0
	return nil
}

func (w *locationPointBatchWriter) closeAbort() {
	if w.stmt != nil {
		_ = w.stmt.Close()
		w.stmt = nil
	}
	if w.tx != nil {
		_ = w.tx.Rollback()
		w.tx = nil
	}
}

// flexibleFloat64 decodes either a JSON number or a quoted numeric string
// (Rails/Dawarich exports frequently emit decimal coordinates as strings).
type flexibleFloat64 struct {
	value float64
	valid bool
}

func (f *flexibleFloat64) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		f.valid = false
		return nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil
		}
		text = strings.TrimSpace(text)
		if text == "" {
			f.valid = false
			return nil
		}
		parsed, err := strconv.ParseFloat(text, 64)
		if err != nil || !isFiniteFloat64(parsed) {
			f.valid = false
			return nil
		}
		f.value = parsed
		f.valid = true
		return nil
	}
	parsed, err := strconv.ParseFloat(string(trimmed), 64)
	if err != nil || !isFiniteFloat64(parsed) {
		f.valid = false
		return nil
	}
	f.value = parsed
	f.valid = true
	return nil
}

// flexibleTimestamp decodes unix seconds, unix milliseconds, RFC3339, or
// PostgreSQL/Dawarich timestamp strings into a UTC time.Time.
type flexibleTimestamp struct {
	value time.Time
	valid bool
}

func (t *flexibleTimestamp) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		t.valid = false
		return nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil
		}
		parsed, ok := parseFlexibleLocationTimestamp(text)
		t.value = parsed
		t.valid = ok
		return nil
	}
	parsed, ok := parseFlexibleLocationTimestamp(string(trimmed))
	t.value = parsed
	t.valid = ok
	return nil
}

// flexibleMotionText accepts either a JSON string ("walking") or a JSON array
// of strings (["walking", "stationary"]) as emitted by Dawarich / OwnTracks.
type flexibleMotionText struct {
	value string
}

func (m *flexibleMotionText) UnmarshalJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		m.value = ""
		return nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			m.value = strings.TrimSpace(text)
		}
		return nil
	}
	if trimmed[0] == '[' {
		var items []string
		if err := json.Unmarshal(trimmed, &items); err == nil {
			var cleaned []string
			for _, item := range items {
				if s := strings.TrimSpace(item); s != "" {
					cleaned = append(cleaned, s)
				}
			}
			m.value = strings.Join(cleaned, ",")
		}
		return nil
	}
	return nil
}

// Keep whole seconds out of floating-point arithmetic so adjacent readings
// stay distinct even when the source reports Unix nanoseconds.
func parseLocationUnixTime(raw string) (time.Time, bool) {
	whole, decimal, _ := strings.Cut(raw, ".")
	units, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || units <= 0 {
		return time.Time{}, false
	}
	unitsPerSecond := int64(1)
	switch {
	case units >= 1e17:
		unitsPerSecond = 1e9
	case units >= 1e14:
		unitsPerSecond = 1e6
	case units >= 1e11:
		unitsPerSecond = 1e3
	}
	seconds := units / unitsPerSecond
	nanosPerUnit := int64(time.Second) / unitsPerSecond
	nanos := units % unitsPerSecond * nanosPerUnit
	if decimal != "" {
		frac, err := strconv.ParseFloat("0."+decimal, 64)
		if err != nil {
			return time.Time{}, false
		}
		nanos += int64(math.Round(frac * float64(nanosPerUnit)))
	}
	recordedAt := time.Unix(seconds, nanos).UTC()
	return recordedAt, recordedAt.Unix() >= locationMinReasonableUnixSeconds && recordedAt.Unix() < locationMaxReasonableUnixSeconds
}

func parseFlexibleLocationTimestamp(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	if num, err := strconv.ParseFloat(trimmed, 64); err == nil {
		if strings.ContainsAny(trimmed, "eE") {
			trimmed = strconv.FormatFloat(num, 'f', -1, 64)
		}
		return parseLocationUnixTime(trimmed)
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02T15:04:05-0700",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999-0700",
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02 15:04:05.999999999Z",
		"2006-01-02 15:04:05.999999999 UTC",
		"2006-01-02 15:04:05 -0700",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05-0700",
		"2006-01-02 15:04:05-07",
		"2006-01-02 15:04:05Z",
		"2006-01-02 15:04:05 UTC",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		parsed, err := time.Parse(layout, trimmed)
		if err == nil {
			sec := parsed.Unix()
			if sec < locationMinReasonableUnixSeconds || sec >= locationMaxReasonableUnixSeconds {
				return time.Time{}, false
			}
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}

type dawarichTrackIdentifier string

func (id *dawarichTrackIdentifier) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		var number json.Number
		if err := json.Unmarshal(raw, &number); err != nil {
			return nil
		}
		text = number.String()
	}
	*id = dawarichTrackIdentifier(text)
	return nil
}

// dawarichPointFields is a typed decoding target for Dawarich JSON records,
// GeoJSON feature properties, and Postgres geodata JSONB payloads.
type dawarichPointFields struct {
	Latitude           flexibleFloat64         `json:"latitude"`
	Lat                flexibleFloat64         `json:"lat"`
	Longitude          flexibleFloat64         `json:"longitude"`
	Lon                flexibleFloat64         `json:"lon"`
	Lng                flexibleFloat64         `json:"lng"`
	Timestamp          flexibleTimestamp       `json:"timestamp"`
	RecordedAt         flexibleTimestamp       `json:"recorded_at"`
	Tst                flexibleTimestamp       `json:"tst"`
	CreatedAt          flexibleTimestamp       `json:"created_at"`
	Altitude           flexibleFloat64         `json:"altitude"`
	Alt                flexibleFloat64         `json:"alt"`
	Elevation          flexibleFloat64         `json:"elevation"`
	HorizontalAccuracy flexibleFloat64         `json:"horizontal_accuracy"`
	Accuracy           flexibleFloat64         `json:"accuracy"`
	Acc                flexibleFloat64         `json:"acc"`
	VerticalAccuracy   flexibleFloat64         `json:"vertical_accuracy"`
	SpeedAccuracy      flexibleFloat64         `json:"speed_accuracy"`
	CourseAccuracy     flexibleFloat64         `json:"course_accuracy"`
	TrackID            dawarichTrackIdentifier `json:"track_id"`
	Vac                flexibleFloat64         `json:"vac"`
	Velocity           flexibleFloat64         `json:"velocity"`
	Speed              flexibleFloat64         `json:"speed"`
	Vel                flexibleFloat64         `json:"vel"`
	Course             flexibleFloat64         `json:"course"`
	Cog                flexibleFloat64         `json:"cog"`
	Bearing            flexibleFloat64         `json:"bearing"`
	City               string                  `json:"city"`
	Locality           string                  `json:"locality"`
	Country            string                  `json:"country"`
	PlaceName          string                  `json:"place_name"`
	Address            string                  `json:"address"`
	Name               string                  `json:"name"`
	Battery            flexibleFloat64         `json:"battery"`
	BatteryLevel       flexibleFloat64         `json:"battery_level"`
	Batt               flexibleFloat64         `json:"batt"`
	Motion             flexibleMotionText      `json:"motion"`
	MotionActivity     string                  `json:"motion_activity"`
	Activity           string                  `json:"activity"`
	Source             string                  `json:"source"`
	SourceName         string                  `json:"source_name"`
	TrackerID          string                  `json:"tracker_id"`
	DeviceID           string                  `json:"device_id"`
	Device             string                  `json:"device"`
	Topic              string                  `json:"topic"`
}

type dawarichGeoJSONGeometry struct {
	Type        string            `json:"type"`
	Coordinates []flexibleFloat64 `json:"coordinates"`
}

type dawarichGeoJSONFeature struct {
	Type       string                  `json:"type"`
	Geometry   dawarichGeoJSONGeometry `json:"geometry"`
	Properties dawarichPointFields     `json:"properties"`
}

func firstValidFloat(candidates ...flexibleFloat64) (float64, bool) {
	for _, c := range candidates {
		if c.valid {
			return c.value, true
		}
	}
	return 0, false
}

func optionalLocationMeasurement(candidates ...flexibleFloat64) *float64 {
	if measurement, present := firstValidFloat(candidates...); present {
		return &measurement
	}
	return nil
}

func firstValidTimestamp(candidates ...flexibleTimestamp) (time.Time, bool) {
	for _, c := range candidates {
		if c.valid {
			return c.value, true
		}
	}
	return time.Time{}, false
}

func firstNonEmptyText(candidates ...string) string {
	for _, c := range candidates {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (f dawarichPointFields) toLocationPoint(geomCoords []flexibleFloat64) (*contract.LocationPoint, bool) {
	lat, hasLat := firstValidFloat(f.Latitude, f.Lat)
	lon, hasLon := firstValidFloat(f.Longitude, f.Lon, f.Lng)
	var geomAlt flexibleFloat64
	if len(geomCoords) >= 2 && geomCoords[0].valid && geomCoords[1].valid {
		// GeoJSON coordinates are [longitude, latitude, altitude?].
		if !hasLon {
			lon = geomCoords[0].value
			hasLon = true
		}
		if !hasLat {
			lat = geomCoords[1].value
			hasLat = true
		}
		if len(geomCoords) >= 3 && geomCoords[2].valid {
			geomAlt = geomCoords[2]
		}
	}
	if !hasLat || !hasLon {
		return nil, false
	}
	recordedAt, hasTime := firstValidTimestamp(f.Timestamp, f.RecordedAt, f.Tst, f.CreatedAt)
	if !hasTime {
		return nil, false
	}
	alt, hasAlt := firstValidFloat(f.Altitude, f.Alt, f.Elevation, geomAlt)
	speed, hasSpeed := firstValidFloat(f.Velocity, f.Speed, f.Vel)
	course, hasCourse := firstValidFloat(f.Course, f.Cog, f.Bearing)
	battery, hasBattery := firstValidFloat(f.Battery, f.BatteryLevel, f.Batt)

	sourceName := firstNonEmptyText(f.SourceName, f.Source, f.TrackerID, f.DeviceID, f.Device, f.Topic)
	if sourceName == "" {
		sourceName = "Dawarich"
	} else if !strings.Contains(strings.ToLower(sourceName), "dawarich") {
		sourceName = "Dawarich (" + sourceName + ")"
	}

	return &contract.LocationPoint{
		RecordedAt:                   timestamppb.New(recordedAt),
		LatitudeDegrees:              lat,
		LongitudeDegrees:             lon,
		AltitudeMeters:               alt,
		HasAltitude:                  hasAlt,
		HorizontalAccuracyMeters:     optionalLocationMeasurement(f.HorizontalAccuracy, f.Accuracy, f.Acc),
		VerticalAccuracyMeters:       optionalLocationMeasurement(f.VerticalAccuracy, f.Vac),
		SpeedAccuracyMetersPerSecond: optionalLocationMeasurement(f.SpeedAccuracy),
		CourseAccuracyDegrees:        optionalLocationMeasurement(f.CourseAccuracy),
		TrackSegmentIdentifier:       strings.TrimSpace(string(f.TrackID)),
		SpeedMetersPerSecond:         speed,
		HasSpeed:                     hasSpeed,
		CourseDegrees:                course,
		HasCourse:                    hasCourse,
		CaptureMode:                  contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_DAWARICH_IMPORT,
		SourceName:                   sourceName,
		MotionActivity:               firstNonEmptyText(f.MotionActivity, f.Motion.value, f.Activity),
		BatteryLevel:                 battery,
		HasBatteryLevel:              hasBattery,
		Locality:                     firstNonEmptyText(f.City, f.Locality),
		Country:                      strings.TrimSpace(f.Country),
		PlaceName:                    firstNonEmptyText(f.PlaceName, f.Name, f.Address),
	}, true
}

// importDawarichPath imports a Dawarich GeoJSON, JSON array, NDJSON, CSV file,
// or directory of such files into location.db.
func importDawarichPath(
	ctx context.Context,
	db *sql.DB,
	inputPath string,
	reportProgress func(phase string, done int64, message string),
) (locationImportStatistics, error) {
	absPath, err := filepath.Abs(strings.TrimSpace(inputPath))
	if err != nil {
		return locationImportStatistics{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return locationImportStatistics{}, fmt.Errorf("cannot read %s: %w", inputPath, err)
	}
	if info.IsDir() {
		var files []string
		if err := filepath.WalkDir(absPath, func(p string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if entry.IsDir() {
				if strings.HasPrefix(entry.Name(), ".") && p != absPath {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(entry.Name(), ".") {
				return nil
			}
			switch strings.ToLower(filepath.Ext(entry.Name())) {
			case ".geojson", ".json", ".ndjson", ".jsonl", ".csv":
				files = append(files, p)
			}
			return nil
		}); err != nil {
			return locationImportStatistics{}, err
		}
		sort.Strings(files)
		if len(files) == 0 {
			return locationImportStatistics{}, fmt.Errorf("no Dawarich GeoJSON, JSON, NDJSON, or CSV files found in %s", inputPath)
		}
		var total locationImportStatistics
		for _, file := range files {
			stats, fileErr := importDawarichFile(ctx, db, file, reportProgress)
			total.merge(stats)
			if fileErr != nil {
				return total, fileErr
			}
		}
		return total, nil
	}
	return importDawarichFile(ctx, db, absPath, reportProgress)
}

func importDawarichFile(
	ctx context.Context,
	db *sql.DB,
	absPath string,
	reportProgress func(phase string, done int64, message string),
) (locationImportStatistics, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return locationImportStatistics{}, err
	}
	file, err := os.Open(absPath)
	if err != nil {
		return locationImportStatistics{}, err
	}
	defer func() { _ = file.Close() }()

	buffered := bufio.NewReaderSize(file, 256*1024)
	firstNonSpace, err := peekFirstNonWhitespaceByte(buffered)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return locationImportStatistics{filesProcessed: 1}, nil
		}
		return locationImportStatistics{}, err
	}

	importName := "dawarich:" + deterministicLocationHash(absPath, fmt.Sprintf("%d:%d", info.Size(), info.ModTime().Unix()))
	writer, err := newLocationPointBatchWriter(ctx, db, "", filepath.Base(absPath), reportProgress)
	if err != nil {
		return locationImportStatistics{}, err
	}
	defer writer.closeAbort()

	ext := strings.ToLower(filepath.Ext(absPath))
	switch {
	case ext == ".csv" || (firstNonSpace != '{' && firstNonSpace != '['):
		err = streamDawarichCSV(buffered, writer)
	default:
		err = streamDawarichJSON(buffered, writer)
	}
	if err != nil {
		return writer.stats, fmt.Errorf("import Dawarich file %s: %w", filepath.Base(absPath), err)
	}
	if err := writer.flush(); err != nil {
		return writer.stats, err
	}
	writer.stats.filesProcessed = 1
	_ = recordAppliedLocationImport(ctx, db, importName, "dawarich", absPath, "", writer.stats)
	return writer.stats, nil
}

func peekFirstNonWhitespaceByte(reader *bufio.Reader) (byte, error) {
	// Skip optional UTF-8 BOM.
	bom, err := reader.Peek(3)
	if err == nil && len(bom) == 3 && bom[0] == 0xEF && bom[1] == 0xBB && bom[2] == 0xBF {
		_, _ = reader.Discard(3)
	}
	for {
		b, readErr := reader.ReadByte()
		if readErr != nil {
			return 0, readErr
		}
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			if err := reader.UnreadByte(); err != nil {
				return 0, err
			}
			return b, nil
		}
	}
}

// streamDawarichJSON handles GeoJSON FeatureCollection, flat JSON arrays,
// wrapped objects ({"points":[...]} / {"data":[...]}), and NDJSON streams
// without loading the entire export into memory.
func streamDawarichJSON(reader *bufio.Reader, writer *locationPointBatchWriter) error {
	dec := json.NewDecoder(reader)
	firstToken, err := dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}

	switch delim := firstToken.(type) {
	case json.Delim:
		switch delim {
		case '[':
			return decodeDawarichPointArray(dec, writer)
		case '{':
			return decodeDawarichObjectOrNDJSON(dec, writer)
		default:
			return fmt.Errorf("unexpected JSON token %q", delim)
		}
	default:
		return fmt.Errorf("unexpected JSON root token %v", firstToken)
	}
}

func decodeDawarichPointArray(dec *json.Decoder, writer *locationPointBatchWriter) error {
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		if err := ingestDawarichJSONElement(raw, writer); err != nil {
			return err
		}
	}
	_, err := dec.Token() // closing ']'
	return err
}

func decodeDawarichObjectOrNDJSON(dec *json.Decoder, writer *locationPointBatchWriter) error {
	// Inspect the first object key to distinguish FeatureCollection / wrapper
	// objects from NDJSON of individual point or GeoJSON Feature objects.
	var (
		isCollection bool
		firstFields  = make([]keyRawPair, 0, 16)
	)
	for dec.More() {
		keyToken, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyToken.(string)
		if !ok {
			return fmt.Errorf("expected JSON object key, got %T", keyToken)
		}
		if key == "features" || key == "points" || key == "data" {
			nextTok, tokErr := dec.Token()
			if tokErr != nil {
				return tokErr
			}
			if d, ok := nextTok.(json.Delim); ok && d == '[' {
				isCollection = true
				if err := decodeDawarichPointArray(dec, writer); err != nil {
					return err
				}
				continue
			}
			// Not an array; consume remainder cleanly if it was an object/value.
			if d, ok := nextTok.(json.Delim); ok && d == '{' {
				if err := skipJSONObjectBody(dec); err != nil {
					return err
				}
			}
			continue
		}
		var rawValue json.RawMessage
		if err := dec.Decode(&rawValue); err != nil {
			return err
		}
		if !isCollection {
			firstFields = append(firstFields, keyRawPair{key: key, raw: rawValue})
		}
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return err
	}

	if !isCollection && len(firstFields) > 0 {
		rawObj, err := reconstructJSONObject(firstFields)
		if err != nil {
			return err
		}
		if err := ingestDawarichJSONElement(rawObj, writer); err != nil {
			return err
		}
	}

	// Continue decoding any trailing NDJSON objects.
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
		if err := ingestDawarichJSONElement(raw, writer); err != nil {
			return err
		}
	}
	return nil
}

type keyRawPair struct {
	key string
	raw json.RawMessage
}

func reconstructJSONObject(pairs []keyRawPair) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for idx, pair := range pairs {
		if idx > 0 {
			buf.WriteByte(',')
		}
		encodedKey, err := json.Marshal(pair.key)
		if err != nil {
			return nil, err
		}
		buf.Write(encodedKey)
		buf.WriteByte(':')
		buf.Write(pair.raw)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func skipJSONObjectBody(dec *json.Decoder) error {
	for dec.More() {
		if _, err := dec.Token(); err != nil {
			return err
		}
		var discard json.RawMessage
		if err := dec.Decode(&discard); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

func ingestDawarichJSONElement(raw []byte, writer *locationPointBatchWriter) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		writer.stats.pointsSkipped++
		return nil
	}
	var feature dawarichGeoJSONFeature
	if err := json.Unmarshal(trimmed, &feature); err == nil && strings.EqualFold(feature.Type, "Feature") {
		if point, ok := feature.Properties.toLocationPoint(feature.Geometry.Coordinates); ok {
			return writer.writePoint(point)
		}
		writer.stats.pointsSkipped++
		return nil
	}
	var flat dawarichPointFields
	if err := json.Unmarshal(trimmed, &flat); err != nil {
		writer.stats.pointsSkipped++
		return nil
	}
	point, ok := flat.toLocationPoint(nil)
	if !ok {
		writer.stats.pointsSkipped++
		return nil
	}
	return writer.writePoint(point)
}

func streamDawarichCSV(reader *bufio.Reader, writer *locationPointBatchWriter) error {
	return streamDawarichCSVPoints(reader, writer.writePoint, func() {
		writer.stats.pointsSkipped++
	})
}

func streamDawarichCSVPoints(
	reader *bufio.Reader,
	emitPoint func(*contract.LocationPoint) error,
	onSkippedRow func(),
) error {
	csvReader := csv.NewReader(reader)
	csvReader.FieldsPerRecord = -1
	csvReader.LazyQuotes = true

	headerRow, err := csvReader.Read()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("read CSV header: %w", err)
	}
	columns := map[string]int{}
	for idx, col := range headerRow {
		normalized := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(col, "\uFEFF")))
		if normalized != "" {
			columns[normalized] = idx
		}
	}

	colIndex := func(names ...string) int {
		for _, name := range names {
			if idx, ok := columns[name]; ok {
				return idx
			}
		}
		return -1
	}

	latIdx := colIndex("latitude", "lat")
	lonIdx := colIndex("longitude", "lon", "lng")
	timeIdx := colIndex("timestamp", "recorded_at", "tst", "time", "created_at")
	if latIdx < 0 || lonIdx < 0 || timeIdx < 0 {
		return fmt.Errorf("CSV header must include latitude, longitude, and timestamp columns")
	}
	altIdx := colIndex("altitude", "alt", "elevation")
	hAccIdx := colIndex("horizontal_accuracy", "accuracy", "acc")
	vAccIdx := colIndex("vertical_accuracy", "vac")
	speedAccuracyIdx := colIndex("speed_accuracy")
	courseAccuracyIdx := colIndex("course_accuracy")
	trackIdx := colIndex("track_id")
	speedIdx := colIndex("velocity", "speed", "vel")
	courseIdx := colIndex("course", "cog", "bearing")
	cityIdx := colIndex("city", "locality")
	countryIdx := colIndex("country")
	placeIdx := colIndex("place_name", "name", "address")
	batteryIdx := colIndex("battery", "battery_level", "batt")
	motionIdx := colIndex("motion_activity", "motion", "activity")
	sourceIdx := colIndex("source_name", "source", "tracker_id", "device_id", "device", "topic")
	geodataIdx := colIndex("geodata", "raw_data")

	cell := func(row []string, idx int) string {
		if idx < 0 || idx >= len(row) {
			return ""
		}
		val := strings.TrimSpace(row[idx])
		if val == `\N` || strings.EqualFold(val, "null") {
			return ""
		}
		return val
	}
	parseOptFloat := func(raw string) flexibleFloat64 {
		if raw == "" {
			return flexibleFloat64{}
		}
		v, parseErr := strconv.ParseFloat(raw, 64)
		if parseErr != nil || !isFiniteFloat64(v) {
			return flexibleFloat64{}
		}
		return flexibleFloat64{value: v, valid: true}
	}
	markSkipped := func() {
		if onSkippedRow != nil {
			onSkippedRow()
		}
	}

	for {
		row, readErr := csvReader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			markSkipped()
			continue
		}

		var fields dawarichPointFields
		if geodataRaw := cell(row, geodataIdx); geodataRaw != "" && strings.HasPrefix(geodataRaw, "{") {
			var nested dawarichGeoJSONFeature
			if err := json.Unmarshal([]byte(geodataRaw), &nested); err == nil && (nested.Type != "" || nested.Properties.HorizontalAccuracy.valid || nested.Properties.Speed.valid || nested.Properties.BatteryLevel.valid) {
				fields = nested.Properties
			} else {
				_ = json.Unmarshal([]byte(geodataRaw), &fields)
			}
		}
		if v := parseOptFloat(cell(row, latIdx)); v.valid {
			fields.Latitude = v
		}
		if v := parseOptFloat(cell(row, lonIdx)); v.valid {
			fields.Longitude = v
		}
		if ts, ok := parseFlexibleLocationTimestamp(cell(row, timeIdx)); ok {
			fields.Timestamp = flexibleTimestamp{value: ts, valid: true}
		}
		if v := parseOptFloat(cell(row, altIdx)); v.valid {
			fields.Altitude = v
		}
		if v := parseOptFloat(cell(row, hAccIdx)); v.valid {
			fields.HorizontalAccuracy = v
		}
		if v := parseOptFloat(cell(row, vAccIdx)); v.valid {
			fields.VerticalAccuracy = v
		}
		if v := parseOptFloat(cell(row, speedAccuracyIdx)); v.valid {
			fields.SpeedAccuracy = v
		}
		if v := parseOptFloat(cell(row, courseAccuracyIdx)); v.valid {
			fields.CourseAccuracy = v
		}
		if trackID := cell(row, trackIdx); trackID != "" {
			fields.TrackID = dawarichTrackIdentifier(trackID)
		}
		if v := parseOptFloat(cell(row, speedIdx)); v.valid {
			fields.Velocity = v
		}
		if v := parseOptFloat(cell(row, courseIdx)); v.valid {
			fields.Course = v
		}
		if v := parseOptFloat(cell(row, batteryIdx)); v.valid {
			fields.Battery = v
		}
		if s := cell(row, cityIdx); s != "" {
			fields.City = s
		}
		if s := cell(row, countryIdx); s != "" {
			fields.Country = s
		}
		if s := cell(row, placeIdx); s != "" {
			fields.PlaceName = s
		}
		if s := cell(row, motionIdx); s != "" {
			fields.MotionActivity = cleanCSVArrayText(s)
		}
		if s := cell(row, sourceIdx); s != "" {
			fields.SourceName = s
		}

		point, ok := fields.toLocationPoint(nil)
		if !ok {
			markSkipped()
			continue
		}
		if err := emitPoint(point); err != nil {
			return err
		}
	}
	return nil
}

func cleanCSVArrayText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
		trimmed = strings.TrimSuffix(strings.TrimPrefix(trimmed, "{"), "}")
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		var items []string
		if err := json.Unmarshal([]byte(trimmed), &items); err == nil {
			return strings.Join(items, ",")
		}
	}
	return strings.Trim(trimmed, `"`)
}

// importGPXPath imports one .gpx file or every .gpx file under a directory
// into location.db with capture_mode = "gpx".
func importGPXPath(
	ctx context.Context,
	db *sql.DB,
	inputPath string,
	reportProgress func(phase string, done int64, message string),
) (locationImportStatistics, error) {
	absPath, err := filepath.Abs(strings.TrimSpace(inputPath))
	if err != nil {
		return locationImportStatistics{}, err
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return locationImportStatistics{}, fmt.Errorf("cannot read %s: %w", inputPath, err)
	}
	if info.IsDir() {
		var files []string
		if err := filepath.WalkDir(absPath, func(p string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if entry.IsDir() {
				if strings.HasPrefix(entry.Name(), ".") && p != absPath {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasPrefix(entry.Name(), ".") && strings.EqualFold(filepath.Ext(entry.Name()), ".gpx") {
				files = append(files, p)
			}
			return nil
		}); err != nil {
			return locationImportStatistics{}, err
		}
		sort.Strings(files)
		if len(files) == 0 {
			return locationImportStatistics{}, fmt.Errorf("no .gpx files found in %s", inputPath)
		}
		var total locationImportStatistics
		for _, file := range files {
			stats, fileErr := importGPXFile(ctx, db, file, reportProgress)
			total.merge(stats)
			if fileErr != nil {
				return total, fileErr
			}
		}
		return total, nil
	}
	return importGPXFile(ctx, db, absPath, reportProgress)
}

func importGPXFile(
	ctx context.Context,
	db *sql.DB,
	absPath string,
	reportProgress func(phase string, done int64, message string),
) (locationImportStatistics, error) {
	info, err := os.Stat(absPath)
	if err != nil {
		return locationImportStatistics{}, err
	}
	file, err := os.Open(absPath)
	if err != nil {
		return locationImportStatistics{}, err
	}
	defer func() { _ = file.Close() }()

	importName := "gpx:" + deterministicLocationHash(absPath, fmt.Sprintf("%d:%d", info.Size(), info.ModTime().Unix()))
	writer, err := newLocationPointBatchWriter(ctx, db, "", filepath.Base(absPath), reportProgress)
	if err != nil {
		return locationImportStatistics{}, err
	}
	defer writer.closeAbort()

	defaultSource := strings.TrimSuffix(filepath.Base(absPath), filepath.Ext(absPath))
	if err := streamGPXPoints(file, defaultSource, writer); err != nil {
		return writer.stats, fmt.Errorf("parse GPX file %s: %w", filepath.Base(absPath), err)
	}
	if err := writer.flush(); err != nil {
		return writer.stats, err
	}
	writer.stats.filesProcessed = 1
	_ = recordAppliedLocationImport(ctx, db, importName, "gpx", absPath, "", writer.stats)
	return writer.stats, nil
}

func gpxLocationPoint(attributes []xml.Attr) *contract.LocationPoint {
	point := &contract.LocationPoint{CaptureMode: contract.LocationCaptureMode_LOCATION_CAPTURE_MODE_GPX_IMPORT}
	var hasLat, hasLon bool
	for _, attr := range attributes {
		coordinate, err := strconv.ParseFloat(strings.TrimSpace(attr.Value), 64)
		if err != nil {
			continue
		}
		switch strings.ToLower(attr.Name.Local) {
		case "lat":
			point.LatitudeDegrees, hasLat = coordinate, true
		case "lon":
			point.LongitudeDegrees, hasLon = coordinate, true
		}
	}
	if !hasLat || !hasLon {
		return nil
	}
	return point
}

func readGPXMeasurement(point *contract.LocationPoint, name, text string) {
	if name == "name" {
		point.PlaceName = text
		return
	}
	if name == "time" {
		if recordedAt, ok := parseFlexibleLocationTimestamp(text); ok {
			point.RecordedAt = timestamppb.New(recordedAt)
		}
		return
	}
	measurement, err := strconv.ParseFloat(text, 64)
	if err != nil || !isFiniteFloat64(measurement) {
		return
	}
	switch name {
	case "ele":
		point.AltitudeMeters, point.HasAltitude = measurement, true
	case "speed":
		point.SpeedMetersPerSecond, point.HasSpeed = measurement, true
	case "course":
		point.CourseDegrees, point.HasCourse = measurement, true
	case "hacc", "horizontalaccuracy", "horizontal_accuracy", "accuracy":
		point.HorizontalAccuracyMeters = &measurement
	case "vacc", "verticalaccuracy", "vertical_accuracy":
		point.VerticalAccuracyMeters = &measurement
	case "speed_accuracy":
		point.SpeedAccuracyMetersPerSecond = &measurement
	case "course_accuracy":
		point.CourseAccuracyDegrees = &measurement
	}
}

func streamGPXPoints(reader io.Reader, defaultSource string, writer *locationPointBatchWriter) error {
	decoder := xml.NewDecoder(reader)
	var (
		creatorName, metadataName, trackName string
		trackSegmentIdentifier               string
		inMetadata, inTrack                  bool
		current                              *contract.LocationPoint
	)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch element := token.(type) {
		case xml.StartElement:
			local := strings.ToLower(element.Name.Local)
			switch local {
			case "gpx":
				for _, attr := range element.Attr {
					if strings.EqualFold(attr.Name.Local, "creator") {
						creatorName = strings.TrimSpace(attr.Value)
					}
				}
			case "metadata":
				inMetadata = true
			case "trk", "rte":
				inTrack = true
				trackName = ""
				trackSegmentIdentifier = ""
			case "trkseg":
				trackSegmentIdentifier = ""
			case "trkpt", "rtept", "wpt":
				current = gpxLocationPoint(element.Attr)
			case "ele", "time", "speed", "course", "name",
				"hacc", "horizontalaccuracy", "horizontal_accuracy", "accuracy",
				"vacc", "verticalaccuracy", "vertical_accuracy", "speed_accuracy", "course_accuracy":
				var text string
				if err := decoder.DecodeElement(&text, &element); err != nil {
					return err
				}
				text = strings.TrimSpace(text)
				switch {
				case current != nil:
					readGPXMeasurement(current, local, text)
				case local == "name" && inTrack:
					trackName = text
				case local == "name" && inMetadata:
					metadataName = text
				}
			}
		case xml.EndElement:
			switch strings.ToLower(element.Name.Local) {
			case "metadata":
				inMetadata = false
			case "trk", "rte":
				inTrack = false
				trackName = ""
				trackSegmentIdentifier = ""
			case "trkseg":
				trackSegmentIdentifier = ""
			case "trkpt", "rtept", "wpt":
				if current == nil || current.RecordedAt == nil {
					writer.stats.pointsSkipped++
					current = nil
					continue
				}
				current.SourceName = firstNonEmptyText(trackName, metadataName, creatorName, defaultSource, "GPX")
				if trackSegmentIdentifier == "" {
					trackSegmentIdentifier = deterministicLocationHash(current.SourceName, current.RecordedAt.AsTime().Format(time.RFC3339Nano))
				}
				current.TrackSegmentIdentifier = trackSegmentIdentifier
				if err := writer.writePoint(current); err != nil {
					return err
				}
				current = nil
			}
		}
	}
}
