package location

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type locationTrackExportFormat string

const (
	locationTrackExportFormatGPX     locationTrackExportFormat = "gpx"
	locationTrackExportFormatGeoJSON locationTrackExportFormat = "geojson"
	locationTrackExportFormatTSV     locationTrackExportFormat = "tsv"
	locationTrackExportFormatRawTSV  locationTrackExportFormat = "raw-tsv"
)

func parseLocationTrackExportFormat(raw string) (locationTrackExportFormat, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "gpx":
		return locationTrackExportFormatGPX, nil
	case "geojson":
		return locationTrackExportFormatGeoJSON, nil
	case "tsv":
		return locationTrackExportFormatTSV, nil
	case "raw-tsv":
		return locationTrackExportFormatRawTSV, nil
	default:
		return "", fmt.Errorf("unsupported track format %q (expected gpx, geojson, tsv, or raw-tsv)", raw)
	}
}

type locationTrackExportOptions struct {
	afterUTC          time.Time
	beforeUTC         time.Time
	format            locationTrackExportFormat
	accuracy          locationTrackAccuracyFilter
	captureModeFilter locationCaptureModeKey
	outputFilePath    string
}

type locationTrackStatistics struct {
	locationTrackSelectionCounts
	locationTrackCoverage
	exportedPointCount       int
	p90IntervalSeconds       float64
	p90StepDistanceMeters    float64
	duration                 time.Duration
	medianIntervalSeconds    float64
	medianStepDistanceMeters float64
	hasBounds                bool
	minLatitudeDegrees       float64
	maxLatitudeDegrees       float64
	minLongitudeDegrees      float64
	maxLongitudeDegrees      float64
	firstPointTimeUTC        time.Time
	lastPointTimeUTC         time.Time
	captureModes             []locationCaptureModeKey
}

type locationTrackExportResult struct {
	stats           locationTrackStatistics
	renderedPayload string
	outputFilePath  string
	format          locationTrackExportFormat
	accuracy        locationTrackAccuracyFilter
}

func readLocationTrackWindow(ctx context.Context, db *sql.DB, mode locationCaptureModeKey, after, before time.Time) ([]storedLocationPoint, error) {
	var where []string
	var args []any
	if !after.IsZero() {
		where = append(where, "(recorded_unix, recorded_nanos) >= (?, ?)")
		args = append(args, after.Unix(), after.Nanosecond())
	}
	if !before.IsZero() {
		where = append(where, "(recorded_unix, recorded_nanos) <= (?, ?)")
		args = append(args, before.Unix(), before.Nanosecond())
	}
	if mode != "" {
		where = append(where, "capture_mode = ?")
		args = append(args, string(mode))
	}
	whereSQL := "ORDER BY recorded_unix, recorded_nanos, content_hash"
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ") + " " + whereSQL
	}
	return readStoredLocationPoints(ctx, db, whereSQL, args...)
}

func buildLocationTrackExport(
	ctx context.Context,
	db *sql.DB,
	opts locationTrackExportOptions,
) (locationTrackExportResult, error) {
	rawPoints, err := readLocationTrackWindow(ctx, db, opts.captureModeFilter, opts.afterUTC, opts.beforeUTC)
	if err != nil {
		return locationTrackExportResult{}, err
	}

	var stats locationTrackStatistics
	var payload string
	if opts.format == locationTrackExportFormatRawTSV {
		stats.rawPointCount = len(rawPoints)
		stats.describeObservations(rawPoints)
		for _, point := range rawPoints {
			if !point.horizontalAccuracyMeters.Valid {
				stats.unknownAccuracyCount++
			}
		}
		payload = renderLocationTrackTSV([]locationTrackSegment{rawPoints}, "Archived observations. Empty fields are unknown. Negative accuracy marks an invalid measurement.", true)
	} else {
		segments, trackStats := deriveLocationTrack(rawPoints, opts.accuracy)
		stats = trackStats
		payload, err = renderLocationTrackPayload(opts.format, segments, stats, opts.accuracy)
		if err != nil {
			return locationTrackExportResult{}, err
		}
	}

	outputPath := strings.TrimSpace(opts.outputFilePath)
	if outputPath != "" {
		absOut, absErr := filepath.Abs(outputPath)
		if absErr != nil {
			return locationTrackExportResult{}, absErr
		}
		if err := os.MkdirAll(filepath.Dir(absOut), 0o755); err != nil {
			return locationTrackExportResult{}, err
		}
		if err := os.WriteFile(absOut, []byte(payload), 0o644); err != nil {
			return locationTrackExportResult{}, err
		}
		outputPath = absOut
	}

	return locationTrackExportResult{
		stats:           stats,
		renderedPayload: payload,
		outputFilePath:  outputPath,
		format:          opts.format,
		accuracy:        opts.accuracy,
	}, nil
}

type locationTrackAccuracyFilter struct {
	maxMeters    float64
	requireKnown bool
}

var defaultLocationTrackAccuracy = locationTrackAccuracyFilter{maxMeters: 65}

type locationTrackSelectionCounts struct {
	rawPointCount                    int
	unknownAccuracyCount             int
	filteredOutAccuracyCount         int
	collapsedDuplicateTimestampCount int
}

// An absent estimate says nothing about accuracy. Negative values explicitly
// invalidate the coordinate, even when the caller removes the upper limit.
func (counts *locationTrackSelectionCounts) accepts(point storedLocationPoint, filter locationTrackAccuracyFilter) bool {
	counts.rawPointCount++
	accuracy := point.horizontalAccuracyMeters
	if !accuracy.Valid {
		counts.unknownAccuracyCount++
		if !filter.requireKnown && !isNullIslandCoordinate(point.latitudeDegrees, point.longitudeDegrees) {
			return true
		}
	} else if accuracy.Float64 >= 0 && (filter.maxMeters == 0 || accuracy.Float64 <= filter.maxMeters) {
		return true
	}
	counts.filteredOutAccuracyCount++
	return false
}

// Choose one fix per second for the derived route only. Prefer known
// accuracy, then use capture mode to break ties within two metres.
func trackPointShouldReplace(existing, candidate storedLocationPoint) bool {
	a, b := existing.horizontalAccuracyMeters, candidate.horizontalAccuracyMeters
	if a.Valid != b.Valid {
		return b.Valid
	}
	if a.Valid && math.Abs(a.Float64-b.Float64) >= 2 {
		return b.Float64 < a.Float64
	}
	existingPriority := locationCaptureModeTrackPriority(existing.captureMode)
	candidatePriority := locationCaptureModeTrackPriority(candidate.captureMode)
	if existingPriority != candidatePriority {
		return candidatePriority > existingPriority
	}
	return b.Valid && b.Float64 < a.Float64
}

const locationTrackGapInterval = time.Minute

type locationTrackCoverage struct {
	totalDistanceMeters   float64
	connectedStepCount    int
	gapCount              int
	longIntervalCount     int
	gapDuration           time.Duration
	gapDisplacementMeters float64
	displacedGapCount     int
	largestDisplacedGap   locationTrackGap
}

type locationTrackGap struct {
	displacementMeters float64
	duration           time.Duration
}

type locationSourceSegments map[locationCaptureModeKey]string

// A different provider can have an overlapping recording. Compare each
// segment with its predecessor in the same capture mode. GPX track names
// can change between segments, even within a single file.
func (segments locationSourceSegments) startsNewSegment(pt storedLocationPoint) bool {
	if pt.trackSegmentIdentifier == "" {
		return false
	}
	previous := segments[pt.captureMode]
	segments[pt.captureMode] = pt.trackSegmentIdentifier
	return previous != "" && previous != pt.trackSegmentIdentifier
}

// Use the same break for every geometry, step statistic and distance.
// Displacement across a break is evidence about its endpoints only.
func (coverage *locationTrackCoverage) addInterval(previous, next storedLocationPoint, newSegment bool) (duration time.Duration, meters float64, gap bool) {
	duration = next.recordedTimeUTC().Sub(previous.recordedTimeUTC())
	meters = haversineDistanceMeters(previous.latitudeDegrees, previous.longitudeDegrees, next.latitudeDegrees, next.longitudeDegrees)
	if duration > locationTrackGapInterval {
		coverage.longIntervalCount++
	}
	displacedGap := duration > locationTrackGapInterval && meters > 50
	if !newSegment && !displacedGap {
		coverage.totalDistanceMeters += meters
		coverage.connectedStepCount++
		return duration, meters, false
	}
	coverage.gapCount++
	coverage.gapDuration += duration
	coverage.gapDisplacementMeters += meters
	if displacedGap {
		coverage.displacedGapCount++
		largest := coverage.largestDisplacedGap
		if meters > largest.displacementMeters || (meters == largest.displacementMeters && duration > largest.duration) {
			coverage.largestDisplacedGap = locationTrackGap{displacementMeters: meters, duration: duration}
		}
	}
	return duration, meters, true
}

type locationTrackSegment []storedLocationPoint

func (pt *storedLocationPoint) omitInvalidTrackMeasurements() {
	if pt.verticalAccuracyMeters.Valid && pt.verticalAccuracyMeters.Float64 <= 0 {
		pt.altitudeMeters = sql.NullFloat64{}
		pt.ellipsoidalAltitudeMeters = sql.NullFloat64{}
		pt.verticalAccuracyMeters = sql.NullFloat64{}
	}
	if pt.speedMetersPerSecond.Float64 < 0 || pt.speedAccuracyMetersPerSecond.Float64 < 0 {
		pt.speedMetersPerSecond = sql.NullFloat64{}
		pt.speedAccuracyMetersPerSecond = sql.NullFloat64{}
	}
	if pt.courseDegrees.Float64 < 0 || pt.courseDegrees.Float64 > 360 || pt.courseAccuracyDegrees.Float64 < 0 {
		pt.courseDegrees = sql.NullFloat64{}
		pt.courseAccuracyDegrees = sql.NullFloat64{}
	}
}

// Reuse the ordered input slice for the derived points. Raw exports skip this
// step so they keep all reports, including simultaneous and invalid fixes.
func deriveLocationTrack(raw []storedLocationPoint, filter locationTrackAccuracyFilter) ([]locationTrackSegment, locationTrackStatistics) {
	var counts locationTrackSelectionCounts
	points := raw[:0]
	for _, pt := range raw {
		if !counts.accepts(pt, filter) {
			continue
		}
		if last := len(points) - 1; last >= 0 && points[last].recordedUnix == pt.recordedUnix {
			counts.collapsedDuplicateTimestampCount++
			if trackPointShouldReplace(points[last], pt) {
				points[last] = pt
			}
			continue
		}
		points = append(points, pt)
	}

	var segments []locationTrackSegment
	segmentStart := 0
	sourceSegments := make(locationSourceSegments)
	stats := locationTrackStatistics{locationTrackSelectionCounts: counts}
	stats.describeObservations(points)
	if len(points) == 0 {
		return nil, stats
	}
	intervals := make([]float64, 0, len(points)-1)
	steps := make([]float64, 0, len(points)-1)

	for idx, pt := range points {
		points[idx].omitInvalidTrackMeasurements()
		newSegment := sourceSegments.startsNewSegment(pt)
		if idx > 0 {
			interval, step, gap := stats.addInterval(points[idx-1], pt, newSegment)
			intervals = append(intervals, interval.Seconds())
			if gap {
				segments = append(segments, points[segmentStart:idx])
				segmentStart = idx
			} else {
				steps = append(steps, step)
			}
		}
	}
	segments = append(segments, points[segmentStart:])

	stats.medianIntervalSeconds = percentileFloat64(intervals, 0.5)
	stats.p90IntervalSeconds = percentileFloat64(intervals, 0.9)
	stats.medianStepDistanceMeters = percentileFloat64(steps, 0.5)
	stats.p90StepDistanceMeters = percentileFloat64(steps, 0.9)
	return segments, stats
}

func (stats *locationTrackStatistics) describeObservations(points []storedLocationPoint) {
	stats.exportedPointCount = len(points)
	if len(points) == 0 {
		return
	}
	stats.minLatitudeDegrees, stats.maxLatitudeDegrees = math.MaxFloat64, -math.MaxFloat64
	stats.minLongitudeDegrees, stats.maxLongitudeDegrees = math.MaxFloat64, -math.MaxFloat64
	modeSet := map[locationCaptureModeKey]struct{}{}
	for _, pt := range points {
		modeSet[pt.captureMode] = struct{}{}
		stats.hasBounds = true
		stats.minLatitudeDegrees = min(stats.minLatitudeDegrees, pt.latitudeDegrees)
		stats.maxLatitudeDegrees = max(stats.maxLatitudeDegrees, pt.latitudeDegrees)
		stats.minLongitudeDegrees = min(stats.minLongitudeDegrees, pt.longitudeDegrees)
		stats.maxLongitudeDegrees = max(stats.maxLongitudeDegrees, pt.longitudeDegrees)
	}
	stats.firstPointTimeUTC = points[0].recordedTimeUTC()
	stats.lastPointTimeUTC = points[len(points)-1].recordedTimeUTC()
	stats.duration = stats.lastPointTimeUTC.Sub(stats.firstPointTimeUTC)
	stats.captureModes = sortedLocationCaptureModes(modeSet)
}

func renderLocationTrackPayload(
	format locationTrackExportFormat,
	segments []locationTrackSegment,
	stats locationTrackStatistics,
	filter locationTrackAccuracyFilter,
) (string, error) {
	switch format {
	case locationTrackExportFormatGPX:
		return renderLocationTrackGPX(segments, stats, filter)
	case locationTrackExportFormatGeoJSON:
		return renderLocationTrackGeoJSON(segments, stats, filter)
	case locationTrackExportFormatTSV:
		return renderLocationTrackTSV(segments, formatTrackSummaryLine(stats, filter), false), nil
	default:
		return "", errors.New("unsupported track format")
	}
}

type gpxDocument struct {
	XMLName             xml.Name     `xml:"gpx"`
	Version             string       `xml:"version,attr"`
	Creator             string       `xml:"creator,attr"`
	Xmlns               string       `xml:"xmlns,attr"`
	ExtensionsNamespace string       `xml:"xmlns:ot,attr"`
	Metadata            *gpxMetadata `xml:"metadata,omitempty"`
	Tracks              []gpxTrack   `xml:"trk"`
}

type gpxMetadata struct {
	Name   string     `xml:"name,omitempty"`
	Desc   string     `xml:"desc,omitempty"`
	Time   string     `xml:"time,omitempty"`
	Bounds *gpxBounds `xml:"bounds,omitempty"`
}

type gpxBounds struct {
	MinLat string `xml:"minlat,attr"`
	MinLon string `xml:"minlon,attr"`
	MaxLat string `xml:"maxlat,attr"`
	MaxLon string `xml:"maxlon,attr"`
}

type gpxTrack struct {
	Name     string            `xml:"name,omitempty"`
	Desc     string            `xml:"desc,omitempty"`
	Segments []gpxTrackSegment `xml:"trkseg"`
}

type gpxTrackSegment struct {
	Points []gpxTrackPoint `xml:"trkpt"`
}

type gpxTrackPoint struct {
	Lat        string                `xml:"lat,attr"`
	Lon        string                `xml:"lon,attr"`
	Ele        string                `xml:"ele,omitempty"`
	Time       string                `xml:"time"`
	Extensions locationTrackEvidence `xml:"extensions"`
}

type locationTrackEvidence struct {
	Mode               locationCaptureModeKey `xml:"ot:capture_mode" json:"capture_mode"`
	HorizontalAccuracy *float64               `xml:"ot:horizontal_accuracy,omitempty" json:"horizontal_accuracy_meters"`
	VerticalAccuracy   *float64               `xml:"ot:vertical_accuracy,omitempty" json:"vertical_accuracy_meters"`
	Speed              *float64               `xml:"ot:speed,omitempty" json:"speed_meters_per_second"`
	SpeedAccuracy      *float64               `xml:"ot:speed_accuracy,omitempty" json:"speed_accuracy_meters_per_second"`
	Course             *float64               `xml:"ot:course,omitempty" json:"course_degrees"`
	CourseAccuracy     *float64               `xml:"ot:course_accuracy,omitempty" json:"course_accuracy_degrees"`
}

func optionalMeasurement(measurement sql.NullFloat64) *float64 {
	if measurement.Valid {
		return &measurement.Float64
	}
	return nil
}

func (pt storedLocationPoint) trackEvidence() locationTrackEvidence {
	return locationTrackEvidence{
		Mode:               pt.captureMode,
		HorizontalAccuracy: optionalMeasurement(pt.horizontalAccuracyMeters),
		VerticalAccuracy:   optionalMeasurement(pt.verticalAccuracyMeters),
		Speed:              optionalMeasurement(pt.speedMetersPerSecond),
		SpeedAccuracy:      optionalMeasurement(pt.speedAccuracyMetersPerSecond),
		Course:             optionalMeasurement(pt.courseDegrees),
		CourseAccuracy:     optionalMeasurement(pt.courseAccuracyDegrees),
	}
}

func locationDecimal(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func renderLocationTrackGPX(
	segments []locationTrackSegment,
	stats locationTrackStatistics,
	filter locationTrackAccuracyFilter,
) (string, error) {
	trackTitle := "OpenTrawl location track"
	if !stats.firstPointTimeUTC.IsZero() {
		trackTitle = fmt.Sprintf("OpenTrawl track %s to %s",
			stats.firstPointTimeUTC.Format("2006-01-02 15:04Z"),
			stats.lastPointTimeUTC.Format("2006-01-02 15:04Z"))
	}
	desc := formatTrackSummaryLine(stats, filter)

	gpxSegments := make([]gpxTrackSegment, len(segments))
	for i, segment := range segments {
		points := make([]gpxTrackPoint, len(segment))
		for j, pt := range segment {
			points[j] = gpxTrackPoint{
				Lat:        locationDecimal(pt.latitudeDegrees),
				Lon:        locationDecimal(pt.longitudeDegrees),
				Time:       pt.recordedTimeUTC().Format(time.RFC3339Nano),
				Ele:        locationMeasurementText(pt.altitudeMeters),
				Extensions: pt.trackEvidence(),
			}
		}
		gpxSegments[i].Points = points
	}

	meta := &gpxMetadata{
		Name: trackTitle,
		Desc: desc,
	}
	if !stats.firstPointTimeUTC.IsZero() {
		meta.Time = stats.firstPointTimeUTC.Format(time.RFC3339Nano)
	}
	if stats.hasBounds {
		meta.Bounds = &gpxBounds{
			MinLat: locationDecimal(stats.minLatitudeDegrees),
			MinLon: locationDecimal(stats.minLongitudeDegrees),
			MaxLat: locationDecimal(stats.maxLatitudeDegrees),
			MaxLon: locationDecimal(stats.maxLongitudeDegrees),
		}
	}

	doc := gpxDocument{
		Version:             "1.1",
		Creator:             "OpenTrawl",
		Xmlns:               "http://www.topografix.com/GPX/1/1",
		Metadata:            meta,
		ExtensionsNamespace: "urn:opentrawl:location",
		Tracks: []gpxTrack{{
			Name:     trackTitle,
			Desc:     desc,
			Segments: gpxSegments,
		}},
	}

	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	encoded, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	buf.Write(encoded)
	buf.WriteByte('\n')
	return buf.String(), nil
}

type geoJSONTrackFeatureCollection struct {
	Type       string                 `json:"type"`
	BBox       []float64              `json:"bbox,omitempty"`
	Properties geoJSONTrackProperties `json:"properties"`
	Features   []geoJSONTrackFeature  `json:"features"`
}

type geoJSONTrackFeature struct {
	Type       string                   `json:"type"`
	Geometry   geoJSONSegmentGeometry   `json:"geometry"`
	Properties geoJSONSegmentProperties `json:"properties"`
}

type geoJSONSegmentProperties struct {
	Segment      int                     `json:"segment"`
	CoordTimes   []string                `json:"coordTimes"`
	Observations []locationTrackEvidence `json:"observations"`
}

// A LineString requires at least two positions. A lone fix is still evidence.
type geoJSONSegmentGeometry [][]float64

func (coordinates geoJSONSegmentGeometry) MarshalJSON() ([]byte, error) {
	if len(coordinates) == 1 {
		return json.Marshal(struct {
			Type        string    `json:"type"`
			Coordinates []float64 `json:"coordinates"`
		}{"Point", coordinates[0]})
	}
	return json.Marshal(struct {
		Type        string      `json:"type"`
		Coordinates [][]float64 `json:"coordinates"`
	}{"LineString", coordinates})
}

type geoJSONTrackProperties struct {
	PointCount            int                      `json:"point_count"`
	TotalDistanceKm       *float64                 `json:"total_distance_km"`
	DurationSeconds       float64                  `json:"duration_seconds"`
	GapCount              int                      `json:"gap_count"`
	GapDurationSeconds    float64                  `json:"gap_duration_seconds"`
	GapDisplacementMeters float64                  `json:"gap_displacement_meters"`
	LongIntervalCount     int                      `json:"intervals_over_60_seconds"`
	MedianIntervalSeconds *float64                 `json:"median_interval_seconds"`
	MedianStepMeters      *float64                 `json:"median_step_meters"`
	MaxAccuracyMeters     float64                  `json:"max_accuracy_meters"`
	RequireKnownAccuracy  bool                     `json:"require_known_accuracy"`
	CaptureModes          []locationCaptureModeKey `json:"capture_modes"`
}

func renderLocationTrackGeoJSON(
	segments []locationTrackSegment,
	stats locationTrackStatistics,
	filter locationTrackAccuracyFilter,
) (string, error) {
	collection := geoJSONTrackFeatureCollection{
		Type: "FeatureCollection",
		Properties: geoJSONTrackProperties{
			PointCount:            stats.exportedPointCount,
			DurationSeconds:       stats.duration.Seconds(),
			GapCount:              stats.gapCount,
			GapDurationSeconds:    stats.gapDuration.Seconds(),
			GapDisplacementMeters: stats.gapDisplacementMeters,
			LongIntervalCount:     stats.longIntervalCount,
			MaxAccuracyMeters:     filter.maxMeters,
			RequireKnownAccuracy:  filter.requireKnown,
			CaptureModes:          stats.captureModes,
		},
		Features: make([]geoJSONTrackFeature, len(segments)),
	}
	if stats.exportedPointCount > 1 {
		collection.Properties.MedianIntervalSeconds = &stats.medianIntervalSeconds
	}
	if stats.connectedStepCount > 0 {
		distanceKm := stats.totalDistanceMeters / 1000
		collection.Properties.TotalDistanceKm = &distanceKm
		collection.Properties.MedianStepMeters = &stats.medianStepDistanceMeters
	}
	for i, segment := range segments {
		feature := &collection.Features[i]
		feature.Type = "Feature"
		feature.Properties.Segment = i + 1
		for _, pt := range segment {
			position := []float64{pt.longitudeDegrees, pt.latitudeDegrees}
			if pt.altitudeMeters.Valid {
				position = append(position, pt.altitudeMeters.Float64)
			}
			feature.Geometry = append(feature.Geometry, position)
			feature.Properties.CoordTimes = append(feature.Properties.CoordTimes, pt.recordedTimeUTC().Format(time.RFC3339Nano))
			feature.Properties.Observations = append(feature.Properties.Observations, pt.trackEvidence())
		}
	}
	if stats.hasBounds {
		collection.BBox = []float64{stats.minLongitudeDegrees, stats.minLatitudeDegrees, stats.maxLongitudeDegrees, stats.maxLatitudeDegrees}
	}
	encoded, err := json.MarshalIndent(collection, "", "  ")
	if err != nil {
		return "", err
	}
	return string(encoded) + "\n", nil
}

func locationMeasurementText(measurement sql.NullFloat64) string {
	if measurement.Valid {
		return locationDecimal(measurement.Float64)
	}
	return ""
}

func locationSourceFlagText(flag sql.NullBool) string {
	if flag.Valid {
		return strconv.FormatBool(flag.Bool)
	}
	return ""
}

func renderLocationTrackTSV(segments []locationTrackSegment, summary string, raw bool) string {
	var b strings.Builder
	b.WriteString("# " + summary + "\n")
	b.WriteString("recorded_at\tlatitude\tlongitude\taltitude_m\taccuracy_m\tspeed_mps\tcourse_deg\tcapture_mode\tsource\tplace")
	b.WriteString("\tvertical_accuracy_m\tspeed_accuracy_mps\tcourse_accuracy_deg\tellipsoidal_altitude_m\tfloor_level\tis_simulated_by_software\tis_produced_by_accessory")
	b.WriteString("\tmotion_activity\tbattery_level\tdevice\tlocality\tcountry")
	if raw {
		b.WriteString("\ttrack_segment_identifier\n")
	} else {
		b.WriteString("\tsegment\n")
	}
	for i, segment := range segments {
		for _, pt := range segment {
			segmentText := strconv.Itoa(i + 1)
			place := firstNonEmptyText(pt.placeName, pt.locality)
			if raw {
				segmentText = sanitizeTSVField(pt.trackSegmentIdentifier)
				place = pt.placeName
			}
			floor := ""
			if pt.floorLevel.Valid {
				floor = strconv.FormatInt(pt.floorLevel.Int64, 10)
			}
			b.WriteString(strings.Join([]string{
				pt.recordedTimeUTC().Format(time.RFC3339Nano),
				locationDecimal(pt.latitudeDegrees), locationDecimal(pt.longitudeDegrees),
				locationMeasurementText(pt.altitudeMeters), locationMeasurementText(pt.horizontalAccuracyMeters),
				locationMeasurementText(pt.speedMetersPerSecond), locationMeasurementText(pt.courseDegrees),
				string(pt.captureMode), sanitizeTSVField(pt.sourceName), sanitizeTSVField(place),
				locationMeasurementText(pt.verticalAccuracyMeters), locationMeasurementText(pt.speedAccuracyMetersPerSecond),
				locationMeasurementText(pt.courseAccuracyDegrees), locationMeasurementText(pt.ellipsoidalAltitudeMeters), floor,
				locationSourceFlagText(pt.isSimulatedBySoftware), locationSourceFlagText(pt.isProducedByAccessory),
				sanitizeTSVField(pt.motionActivity), locationMeasurementText(pt.batteryLevel), sanitizeTSVField(pt.deviceName),
				sanitizeTSVField(pt.locality), sanitizeTSVField(pt.country), segmentText,
			}, "\t"))
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func sanitizeTSVField(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\t", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	return strings.ReplaceAll(cleaned, "\r", " ")
}

func formatTrackSummaryLine(stats locationTrackStatistics, filter locationTrackAccuracyFilter) string {
	parts := []string{locationCountLabel(stats.exportedPointCount, "point")}
	if stats.connectedStepCount > 0 {
		parts = append(parts, formatLocationDistance(stats.totalDistanceMeters)+" within segments")
		parts = append(parts, fmt.Sprintf("median step %.1f m", stats.medianStepDistanceMeters))
	}
	if stats.exportedPointCount >= 2 {
		parts = append(parts, formatTrackBreaks(stats.locationTrackCoverage))
		parts = append(parts, fmt.Sprintf("median interval %.1f s", stats.medianIntervalSeconds))
	}
	parts = append(parts, filter.description())
	if stats.unknownAccuracyCount > 0 {
		parts = append(parts, locationCountLabel(stats.unknownAccuracyCount, "observation")+" without accuracy")
	}
	if len(stats.captureModes) > 0 {
		modeLabels := make([]string, 0, len(stats.captureModes))
		for _, m := range stats.captureModes {
			modeLabels = append(modeLabels, string(m))
		}
		parts = append(parts, "modes: "+strings.Join(modeLabels, ", "))
	}
	return strings.Join(parts, " | ")
}
