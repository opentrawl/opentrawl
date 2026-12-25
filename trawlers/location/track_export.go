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
	"sort"
	"strconv"
	"strings"
	"time"
)

type locationTrackExportFormat string

const (
	locationTrackExportFormatGPX     locationTrackExportFormat = "gpx"
	locationTrackExportFormatGeoJSON locationTrackExportFormat = "geojson"
	locationTrackExportFormatTSV     locationTrackExportFormat = "tsv"
)

func parseLocationTrackExportFormat(raw string) (locationTrackExportFormat, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "gpx":
		return locationTrackExportFormatGPX, nil
	case "geojson":
		return locationTrackExportFormatGeoJSON, nil
	case "tsv":
		return locationTrackExportFormatTSV, nil
	default:
		return "", fmt.Errorf("unsupported track format %q (expected gpx, geojson, or tsv)", raw)
	}
}

type locationTrackExportOptions struct {
	afterUTC                 time.Time
	beforeUTC                time.Time
	format                   locationTrackExportFormat
	maxAccuracyMeters        float64
	captureModeFilter        locationCaptureModeKey
	outputFilePath           string
}

type locationTrackStatistics struct {
	rawPointCount                    int
	filteredOutAccuracyCount         int
	collapsedDuplicateTimestampCount int
	exportedPointCount               int
	totalDistanceMeters              float64
	duration                         time.Duration
	medianIntervalSeconds            float64
	medianStepDistanceMeters         float64
	hasBounds                        bool
	minLatitudeDegrees               float64
	maxLatitudeDegrees               float64
	minLongitudeDegrees              float64
	maxLongitudeDegrees              float64
	firstPointTimeUTC                time.Time
	lastPointTimeUTC                 time.Time
	captureModes                     []locationCaptureModeKey
}

type locationTrackExportResult struct {
	points          []storedLocationPoint
	stats           locationTrackStatistics
	renderedPayload string
	outputFilePath  string
	format          locationTrackExportFormat
	maxAccuracy     float64
}

func buildLocationTrackExport(
	ctx context.Context,
	db *sql.DB,
	opts locationTrackExportOptions,
) (locationTrackExportResult, error) {
	var where []string
	var args []any
	if !opts.afterUTC.IsZero() {
		where = append(where, "recorded_unix >= ?")
		args = append(args, opts.afterUTC.Unix())
	}
	if !opts.beforeUTC.IsZero() {
		where = append(where, "recorded_unix <= ?")
		args = append(args, opts.beforeUTC.Unix())
	}
	if opts.captureModeFilter != "" {
		where = append(where, "capture_mode = ?")
		args = append(args, string(opts.captureModeFilter))
	}
	whereSQL := "ORDER BY recorded_unix ASC, recorded_nanos ASC"
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ") + " " + whereSQL
	}

	rawPoints, err := readStoredLocationPoints(ctx, db, whereSQL, args...)
	if err != nil {
		return locationTrackExportResult{}, err
	}

	filtered := make([]storedLocationPoint, 0, len(rawPoints))
	droppedAccuracy := 0
	for _, pt := range rawPoints {
		if opts.maxAccuracyMeters > 0 && pt.horizontalAccuracyMeters > opts.maxAccuracyMeters {
			droppedAccuracy++
			continue
		}
		filtered = append(filtered, pt)
	}

	deduped, collapsed := deduplicateTrackPointsByTimestamp(filtered)
	stats := computeLocationTrackStatistics(deduped, len(rawPoints), droppedAccuracy, collapsed)

	payload, err := renderLocationTrackPayload(opts.format, deduped, stats, opts.maxAccuracyMeters)
	if err != nil {
		return locationTrackExportResult{}, err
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
		points:          deduped,
		stats:           stats,
		renderedPayload: payload,
		outputFilePath:  outputPath,
		format:          opts.format,
		maxAccuracy:     opts.maxAccuracyMeters,
	}, nil
}

// deduplicateTrackPointsByTimestamp collapses overlapping multi-source fixes
// recorded during the same second, keeping the tighter-accuracy fix (or the
// higher-fidelity capture mode when accuracy is within 2 meters) so route
// overlays never zig-zag between Dawarich, passive, and filming walk streams.
func deduplicateTrackPointsByTimestamp(sortedPoints []storedLocationPoint) ([]storedLocationPoint, int) {
	if len(sortedPoints) <= 1 {
		return sortedPoints, 0
	}
	out := make([]storedLocationPoint, 0, len(sortedPoints))
	collapsed := 0
	for _, candidate := range sortedPoints {
		if len(out) == 0 {
			out = append(out, candidate)
			continue
		}
		lastIdx := len(out) - 1
		if out[lastIdx].recordedUnix == candidate.recordedUnix {
			collapsed++
			if trackPointShouldReplace(out[lastIdx], candidate) {
				out[lastIdx] = candidate
			}
			continue
		}
		out = append(out, candidate)
	}
	return out, collapsed
}

func trackPointShouldReplace(existing, candidate storedLocationPoint) bool {
	return trackPointFixShouldReplace(
		existing.horizontalAccuracyMeters,
		existing.captureMode,
		candidate.horizontalAccuracyMeters,
		candidate.captureMode,
	)
}

func trackPointFixShouldReplace(
	existingAccuracyMeters float64,
	existingMode locationCaptureModeKey,
	candidateAccuracyMeters float64,
	candidateMode locationCaptureModeKey,
) bool {
	if existingAccuracyMeters > 0 && candidateAccuracyMeters > 0 && math.Abs(existingAccuracyMeters-candidateAccuracyMeters) >= 2.0 {
		return candidateAccuracyMeters < existingAccuracyMeters
	}
	exPrio := locationCaptureModeTrackPriority(existingMode)
	caPrio := locationCaptureModeTrackPriority(candidateMode)
	if caPrio != exPrio {
		return caPrio > exPrio
	}
	if existingAccuracyMeters == 0 && candidateAccuracyMeters > 0 {
		return true
	}
	if candidateAccuracyMeters > 0 && existingAccuracyMeters > 0 && candidateAccuracyMeters < existingAccuracyMeters {
		return true
	}
	return false
}

func computeLocationTrackStatistics(
	points []storedLocationPoint,
	rawCount int,
	droppedAccuracyCount int,
	collapsedCount int,
) locationTrackStatistics {
	stats := locationTrackStatistics{
		rawPointCount:                    rawCount,
		filteredOutAccuracyCount:         droppedAccuracyCount,
		collapsedDuplicateTimestampCount: collapsedCount,
		exportedPointCount:               len(points),
		minLatitudeDegrees:               math.MaxFloat64,
		maxLatitudeDegrees:               -math.MaxFloat64,
		minLongitudeDegrees:              math.MaxFloat64,
		maxLongitudeDegrees:              -math.MaxFloat64,
	}
	if len(points) == 0 {
		return stats
	}

	modeSet := map[locationCaptureModeKey]struct{}{}
	intervals := make([]float64, 0, max(len(points)-1, 0))
	steps := make([]float64, 0, max(len(points)-1, 0))

	for idx, pt := range points {
		modeSet[pt.captureMode] = struct{}{}
		stats.hasBounds = true
		if pt.latitudeDegrees < stats.minLatitudeDegrees {
			stats.minLatitudeDegrees = pt.latitudeDegrees
		}
		if pt.latitudeDegrees > stats.maxLatitudeDegrees {
			stats.maxLatitudeDegrees = pt.latitudeDegrees
		}
		if pt.longitudeDegrees < stats.minLongitudeDegrees {
			stats.minLongitudeDegrees = pt.longitudeDegrees
		}
		if pt.longitudeDegrees > stats.maxLongitudeDegrees {
			stats.maxLongitudeDegrees = pt.longitudeDegrees
		}
		if idx > 0 {
			dt := pt.recordedTimeUTC().Sub(points[idx-1].recordedTimeUTC()).Seconds()
			if dt >= 0 {
				intervals = append(intervals, dt)
			}
			step := haversineDistanceMeters(
				points[idx-1].latitudeDegrees,
				points[idx-1].longitudeDegrees,
				pt.latitudeDegrees,
				pt.longitudeDegrees,
			)
			steps = append(steps, step)
			stats.totalDistanceMeters += step
		}
	}

	stats.firstPointTimeUTC = points[0].recordedTimeUTC()
	stats.lastPointTimeUTC = points[len(points)-1].recordedTimeUTC()
	stats.duration = stats.lastPointTimeUTC.Sub(stats.firstPointTimeUTC)
	stats.medianIntervalSeconds = medianFloat64(intervals)
	stats.medianStepDistanceMeters = medianFloat64(steps)
	for mode := range modeSet {
		stats.captureModes = append(stats.captureModes, mode)
	}
	sort.Slice(stats.captureModes, func(i, j int) bool {
		pi := locationCaptureModeTrackPriority(stats.captureModes[i])
		pj := locationCaptureModeTrackPriority(stats.captureModes[j])
		if pi != pj {
			return pi > pj
		}
		return stats.captureModes[i] < stats.captureModes[j]
	})
	return stats
}

func medianFloat64(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2.0
}

func renderLocationTrackPayload(
	format locationTrackExportFormat,
	points []storedLocationPoint,
	stats locationTrackStatistics,
	maxAccuracyMeters float64,
) (string, error) {
	switch format {
	case locationTrackExportFormatGPX:
		return renderLocationTrackGPX(points, stats, maxAccuracyMeters)
	case locationTrackExportFormatGeoJSON:
		return renderLocationTrackGeoJSON(points, stats, maxAccuracyMeters)
	case locationTrackExportFormatTSV:
		return renderLocationTrackTSV(points, stats, maxAccuracyMeters), nil
	default:
		return "", errors.New("unsupported track format")
	}
}

type gpxDocument struct {
	XMLName  xml.Name     `xml:"gpx"`
	Version  string       `xml:"version,attr"`
	Creator  string       `xml:"creator,attr"`
	Xmlns    string       `xml:"xmlns,attr"`
	Metadata *gpxMetadata `xml:"metadata,omitempty"`
	Tracks   []gpxTrack   `xml:"trk"`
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
	Lat  string  `xml:"lat,attr"`
	Lon  string  `xml:"lon,attr"`
	Ele  *string `xml:"ele,omitempty"`
	Time string  `xml:"time"`
}

func renderLocationTrackGPX(
	points []storedLocationPoint,
	stats locationTrackStatistics,
	maxAccuracyMeters float64,
) (string, error) {
	trackTitle := "OpenTrawl location track"
	if !stats.firstPointTimeUTC.IsZero() {
		trackTitle = fmt.Sprintf("OpenTrawl track %s to %s",
			stats.firstPointTimeUTC.Format("2006-01-02 15:04Z"),
			stats.lastPointTimeUTC.Format("2006-01-02 15:04Z"))
	}
	desc := formatTrackSummaryLine(stats, maxAccuracyMeters)

	trkPts := make([]gpxTrackPoint, 0, len(points))
	for _, pt := range points {
		item := gpxTrackPoint{
			Lat:  strconv.FormatFloat(pt.latitudeDegrees, 'f', 6, 64),
			Lon:  strconv.FormatFloat(pt.longitudeDegrees, 'f', 6, 64),
			Time: pt.recordedTimeUTC().Format(time.RFC3339),
		}
		if pt.altitudeMeters.Valid {
			ele := strconv.FormatFloat(pt.altitudeMeters.Float64, 'f', 1, 64)
			item.Ele = &ele
		}
		trkPts = append(trkPts, item)
	}

	meta := &gpxMetadata{
		Name: trackTitle,
		Desc: desc,
	}
	if !stats.firstPointTimeUTC.IsZero() {
		meta.Time = stats.firstPointTimeUTC.Format(time.RFC3339)
	}
	if stats.hasBounds {
		meta.Bounds = &gpxBounds{
			MinLat: strconv.FormatFloat(stats.minLatitudeDegrees, 'f', 6, 64),
			MinLon: strconv.FormatFloat(stats.minLongitudeDegrees, 'f', 6, 64),
			MaxLat: strconv.FormatFloat(stats.maxLatitudeDegrees, 'f', 6, 64),
			MaxLon: strconv.FormatFloat(stats.maxLongitudeDegrees, 'f', 6, 64),
		}
	}

	doc := gpxDocument{
		Version:  "1.1",
		Creator:  "OpenTrawl",
		Xmlns:    "http://www.topografix.com/GPX/1/1",
		Metadata: meta,
		Tracks: []gpxTrack{{
			Name:     trackTitle,
			Desc:     desc,
			Segments: []gpxTrackSegment{{Points: trkPts}},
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
	Type     string                `json:"type"`
	BBox     []float64             `json:"bbox,omitempty"`
	Features []geoJSONTrackFeature `json:"features"`
}

type geoJSONTrackFeature struct {
	Type       string                   `json:"type"`
	Geometry   geoJSONLineString        `json:"geometry"`
	Properties geoJSONTrackProperties   `json:"properties"`
}

type geoJSONLineString struct {
	Type        string      `json:"type"`
	Coordinates [][]float64 `json:"coordinates"`
}

type geoJSONTrackProperties struct {
	PointCount            int      `json:"point_count"`
	TotalDistanceKm       float64  `json:"total_distance_km"`
	DurationSeconds       float64  `json:"duration_seconds"`
	MedianIntervalSeconds float64  `json:"median_interval_seconds"`
	MedianStepMeters      float64  `json:"median_step_meters"`
	MaxAccuracyMeters     float64  `json:"max_accuracy_meters"`
	CaptureModes          []string `json:"capture_modes"`
	CoordTimes            []string `json:"coordTimes"`
}

func renderLocationTrackGeoJSON(
	points []storedLocationPoint,
	stats locationTrackStatistics,
	maxAccuracyMeters float64,
) (string, error) {
	coords := make([][]float64, 0, len(points))
	coordTimes := make([]string, 0, len(points))
	for _, pt := range points {
		lat := math.Round(pt.latitudeDegrees*1e6) / 1e6
		lon := math.Round(pt.longitudeDegrees*1e6) / 1e6
		if pt.altitudeMeters.Valid {
			alt := math.Round(pt.altitudeMeters.Float64*10) / 10
			coords = append(coords, []float64{lon, lat, alt})
		} else {
			coords = append(coords, []float64{lon, lat})
		}
		coordTimes = append(coordTimes, pt.recordedTimeUTC().Format(time.RFC3339))
	}
	modes := make([]string, 0, len(stats.captureModes))
	for _, m := range stats.captureModes {
		modes = append(modes, string(m))
	}
	collection := geoJSONTrackFeatureCollection{
		Type: "FeatureCollection",
		Features: []geoJSONTrackFeature{{
			Type: "Feature",
			Geometry: geoJSONLineString{
				Type:        "LineString",
				Coordinates: coords,
			},
			Properties: geoJSONTrackProperties{
				PointCount:            stats.exportedPointCount,
				TotalDistanceKm:       math.Round((stats.totalDistanceMeters/1000.0)*1000) / 1000,
				DurationSeconds:       math.Round(stats.duration.Seconds()*10) / 10,
				MedianIntervalSeconds: math.Round(stats.medianIntervalSeconds*10) / 10,
				MedianStepMeters:      math.Round(stats.medianStepDistanceMeters*10) / 10,
				MaxAccuracyMeters:     maxAccuracyMeters,
				CaptureModes:          modes,
				CoordTimes:            coordTimes,
			},
		}},
	}
	if stats.hasBounds {
		collection.BBox = []float64{
			math.Round(stats.minLongitudeDegrees*1e6) / 1e6,
			math.Round(stats.minLatitudeDegrees*1e6) / 1e6,
			math.Round(stats.maxLongitudeDegrees*1e6) / 1e6,
			math.Round(stats.maxLatitudeDegrees*1e6) / 1e6,
		}
	}
	encoded, err := json.MarshalIndent(collection, "", "  ")
	if err != nil {
		return "", err
	}
	return string(encoded) + "\n", nil
}

func renderLocationTrackTSV(
	points []storedLocationPoint,
	stats locationTrackStatistics,
	maxAccuracyMeters float64,
) string {
	var b strings.Builder
	b.WriteString("# ")
	b.WriteString(formatTrackSummaryLine(stats, maxAccuracyMeters))
	b.WriteByte('\n')
	b.WriteString("recorded_at\tlatitude\tlongitude\taltitude_m\taccuracy_m\tspeed_mps\tcourse_deg\tcapture_mode\tsource\tplace\n")
	for _, pt := range points {
		altText := ""
		if pt.altitudeMeters.Valid {
			altText = strconv.FormatFloat(pt.altitudeMeters.Float64, 'f', 1, 64)
		}
		accText := ""
		if pt.horizontalAccuracyMeters > 0 {
			accText = strconv.FormatFloat(pt.horizontalAccuracyMeters, 'f', 1, 64)
		}
		speedText := ""
		if pt.speedMetersPerSecond.Valid {
			speedText = strconv.FormatFloat(pt.speedMetersPerSecond.Float64, 'f', 2, 64)
		}
		courseText := ""
		if pt.courseDegrees.Valid {
			courseText = strconv.FormatFloat(pt.courseDegrees.Float64, 'f', 1, 64)
		}
		place := firstNonEmptyText(pt.placeName, pt.locality)
		b.WriteString(pt.recordedTimeUTC().Format(time.RFC3339))
		b.WriteByte('\t')
		b.WriteString(strconv.FormatFloat(pt.latitudeDegrees, 'f', 6, 64))
		b.WriteByte('\t')
		b.WriteString(strconv.FormatFloat(pt.longitudeDegrees, 'f', 6, 64))
		b.WriteByte('\t')
		b.WriteString(altText)
		b.WriteByte('\t')
		b.WriteString(accText)
		b.WriteByte('\t')
		b.WriteString(speedText)
		b.WriteByte('\t')
		b.WriteString(courseText)
		b.WriteByte('\t')
		b.WriteString(string(pt.captureMode))
		b.WriteByte('\t')
		b.WriteString(sanitizeTSVField(pt.sourceName))
		b.WriteByte('\t')
		b.WriteString(sanitizeTSVField(place))
		b.WriteByte('\n')
	}
	return b.String()
}

func sanitizeTSVField(raw string) string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), "\t", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	return strings.ReplaceAll(cleaned, "\r", " ")
}

func formatTrackSummaryLine(stats locationTrackStatistics, maxAccuracyMeters float64) string {
	var parts []string
	parts = append(parts, fmt.Sprintf("%d points", stats.exportedPointCount))
	parts = append(parts, fmt.Sprintf("%.2f km", stats.totalDistanceMeters/1000.0))
	if stats.exportedPointCount >= 2 {
		parts = append(parts, fmt.Sprintf("median interval %.1f s", stats.medianIntervalSeconds))
		parts = append(parts, fmt.Sprintf("median step %.1f m", stats.medianStepDistanceMeters))
	}
	if maxAccuracyMeters > 0 {
		parts = append(parts, fmt.Sprintf("max accuracy %.0f m", maxAccuracyMeters))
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
