package location

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/location/proto/trawl/location"
)

const (
	locationCompareSourceLabelOpenTrawlPassive = "OpenTrawl Passive"
	locationCompareSourceLabelDawarich         = "Dawarich"

	locationCompareWakeupGapMinimumDurationSeconds      = 60.0
	locationCompareWakeupGapMinimumDisplacementMeters   = 50.0
	locationCompareBatteryDrainMinimumSegmentSeconds    = 600.0
	locationCompareBatteryDrainMinimumDischargingCounts = 2
	locationCompareBatteryLevelComparisonEpsilon        = 1e-6
)

type locationSourceComparisonOptions struct {
	afterUTC            time.Time
	beforeUTC           time.Time
	maxAccuracyMeters   float64
	dawarichCSVFilePath string
}

type locationWakeupGapObservation struct {
	displacementMeters    float64
	durationSeconds       float64
	previousRecordedAtUTC time.Time
	nextRecordedAtUTC     time.Time
}

type locationBatteryDrainSummary struct {
	dischargingSegmentCount int
	totalDropPercent        float64
	totalDuration           time.Duration
	drainPercentPerHour     float64
	hasRate                 bool
}

type locationSourceComparisonMetrics struct {
	sourceLabel                    string
	rawPointCount                  int
	accuracyFilteredPointCount     int
	deduplicatedPointCount         int
	firstPointTimeUTC              time.Time
	lastPointTimeUTC               time.Time
	activeSpan                     time.Duration
	activeHourCount                int
	totalDistanceMeters            float64
	medianIntervalSeconds          float64
	p90IntervalSeconds             float64
	medianStepDistanceMeters       float64
	p90StepDistanceMeters          float64
	medianHorizontalAccuracyMeters float64
	hasMedianHorizontalAccuracy    bool
	wakeupGapCount                 int
	largestWakeupGap               locationWakeupGapObservation
	batteryDrain                   locationBatteryDrainSummary
}

type locationSourceComparisonReport struct {
	requestedAfterUTC          time.Time
	requestedBeforeUTC         time.Time
	maxAccuracyMeters          float64
	dawarichCSVFilePath        string
	hasOverlapWindow           bool
	overlapWindowStartUTC      time.Time
	overlapWindowEndUTC        time.Time
	passiveFullRawPointCount   int
	passiveFullWindowStartUTC  time.Time
	passiveFullWindowEndUTC    time.Time
	dawarichFullRawPointCount  int
	dawarichFullWindowStartUTC time.Time
	dawarichFullWindowEndUTC   time.Time
	passiveMetrics             locationSourceComparisonMetrics
	dawarichMetrics            locationSourceComparisonMetrics
}

func buildLocationSourceComparison(
	ctx context.Context,
	db *sql.DB,
	opts locationSourceComparisonOptions,
) (locationSourceComparisonReport, error) {
	passivePoints, err := readLocationPointsForCaptureMode(ctx, db, locationCaptureModeKeyPassive, opts.afterUTC, opts.beforeUTC)
	if err != nil {
		return locationSourceComparisonReport{}, err
	}

	var dawarichPoints []storedLocationPoint
	dawarichCSVPath := strings.TrimSpace(opts.dawarichCSVFilePath)
	if dawarichCSVPath != "" {
		absCSVPath, absErr := filepath.Abs(dawarichCSVPath)
		if absErr != nil {
			return locationSourceComparisonReport{}, absErr
		}
		dawarichCSVPath = absCSVPath
		dawarichPoints, err = readDawarichCSVComparisonPoints(absCSVPath, opts.afterUTC, opts.beforeUTC)
		if err != nil {
			return locationSourceComparisonReport{}, err
		}
	} else {
		dawarichPoints, err = readLocationPointsForCaptureMode(ctx, db, locationCaptureModeKeyDawarich, opts.afterUTC, opts.beforeUTC)
		if err != nil {
			return locationSourceComparisonReport{}, err
		}
	}

	report := locationSourceComparisonReport{
		requestedAfterUTC:         opts.afterUTC,
		requestedBeforeUTC:        opts.beforeUTC,
		maxAccuracyMeters:         opts.maxAccuracyMeters,
		dawarichCSVFilePath:       dawarichCSVPath,
		passiveFullRawPointCount:  len(passivePoints),
		dawarichFullRawPointCount: len(dawarichPoints),
	}

	if len(passivePoints) > 0 {
		report.passiveFullWindowStartUTC = passivePoints[0].recordedTimeUTC()
		report.passiveFullWindowEndUTC = passivePoints[len(passivePoints)-1].recordedTimeUTC()
	}
	if len(dawarichPoints) > 0 {
		report.dawarichFullWindowStartUTC = dawarichPoints[0].recordedTimeUTC()
		report.dawarichFullWindowEndUTC = dawarichPoints[len(dawarichPoints)-1].recordedTimeUTC()
	}

	passiveEvaluated := passivePoints
	dawarichEvaluated := dawarichPoints
	if len(passivePoints) > 0 && len(dawarichPoints) > 0 {
		overlapStart := report.passiveFullWindowStartUTC
		if report.dawarichFullWindowStartUTC.After(overlapStart) {
			overlapStart = report.dawarichFullWindowStartUTC
		}
		overlapEnd := report.passiveFullWindowEndUTC
		if report.dawarichFullWindowEndUTC.Before(overlapEnd) {
			overlapEnd = report.dawarichFullWindowEndUTC
		}
		if !overlapStart.After(overlapEnd) {
			report.hasOverlapWindow = true
			report.overlapWindowStartUTC = overlapStart
			report.overlapWindowEndUTC = overlapEnd
			passiveEvaluated = filterLocationPointsToTimeWindow(passivePoints, overlapStart, overlapEnd)
			dawarichEvaluated = filterLocationPointsToTimeWindow(dawarichPoints, overlapStart, overlapEnd)
		}
	}

	report.passiveMetrics = computeLocationSourceComparisonMetrics(
		locationCompareSourceLabelOpenTrawlPassive,
		passiveEvaluated,
		opts.maxAccuracyMeters,
	)
	report.dawarichMetrics = computeLocationSourceComparisonMetrics(
		locationCompareSourceLabelDawarich,
		dawarichEvaluated,
		opts.maxAccuracyMeters,
	)
	return report, nil
}

func readLocationPointsForCaptureMode(
	ctx context.Context,
	db *sql.DB,
	captureMode locationCaptureModeKey,
	afterUTC time.Time,
	beforeUTC time.Time,
) ([]storedLocationPoint, error) {
	where := []string{"capture_mode = ?"}
	args := []any{string(captureMode)}
	if !afterUTC.IsZero() {
		where = append(where, "recorded_unix >= ?")
		args = append(args, afterUTC.Unix())
	}
	if !beforeUTC.IsZero() {
		where = append(where, "recorded_unix <= ?")
		args = append(args, beforeUTC.Unix())
	}
	whereSQL := "WHERE " + strings.Join(where, " AND ") + " ORDER BY recorded_unix ASC, recorded_nanos ASC"
	return readStoredLocationPoints(ctx, db, whereSQL, args...)
}

func readDawarichCSVComparisonPoints(
	csvFilePath string,
	afterUTC time.Time,
	beforeUTC time.Time,
) ([]storedLocationPoint, error) {
	info, err := os.Stat(csvFilePath)
	if err != nil {
		return nil, fmt.Errorf("cannot read Dawarich CSV %s: %w", csvFilePath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("--dawarich-csv must point to a CSV file, not a directory: %s", csvFilePath)
	}
	file, err := os.Open(csvFilePath)
	if err != nil {
		return nil, fmt.Errorf("open Dawarich CSV %s: %w", csvFilePath, err)
	}
	defer func() { _ = file.Close() }()

	buffered := bufio.NewReaderSize(file, 256*1024)
	if _, peekErr := peekFirstNonWhitespaceByte(buffered); peekErr != nil {
		if errors.Is(peekErr, io.EOF) {
			return nil, nil
		}
		return nil, fmt.Errorf("read Dawarich CSV %s: %w", csvFilePath, peekErr)
	}

	seenHashes := make(map[string]struct{})
	var points []storedLocationPoint
	err = streamDawarichCSVPoints(buffered, func(point *contract.LocationPoint) error {
		stored, ok := storedLocationPointFromComparisonProto(point)
		if !ok {
			return nil
		}
		if !afterUTC.IsZero() && stored.recordedUnix < afterUTC.Unix() {
			return nil
		}
		if !beforeUTC.IsZero() && stored.recordedUnix > beforeUTC.Unix() {
			return nil
		}
		if _, duplicate := seenHashes[stored.contentHash]; duplicate {
			return nil
		}
		seenHashes[stored.contentHash] = struct{}{}
		points = append(points, stored)
		return nil
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("parse Dawarich CSV %s: %w", filepath.Base(csvFilePath), err)
	}

	sort.Slice(points, func(i, j int) bool {
		if points[i].recordedUnix != points[j].recordedUnix {
			return points[i].recordedUnix < points[j].recordedUnix
		}
		if points[i].recordedNanos != points[j].recordedNanos {
			return points[i].recordedNanos < points[j].recordedNanos
		}
		return points[i].contentHash < points[j].contentHash
	})
	return points, nil
}

func storedLocationPointFromComparisonProto(point *contract.LocationPoint) (storedLocationPoint, bool) {
	if err := validateLocationPointFields(point); err != nil {
		return storedLocationPoint{}, false
	}
	lat := point.GetLatitudeDegrees()
	lon := point.GetLongitudeDegrees()
	hAcc := point.GetHorizontalAccuracyMeters()
	if hAcc < 0 {
		return storedLocationPoint{}, false
	}
	if isNullIslandCoordinate(lat, lon) && hAcc <= 0 {
		return storedLocationPoint{}, false
	}
	vAcc := point.GetVerticalAccuracyMeters()
	if vAcc < 0 {
		vAcc = 0
	}

	recordedUnix := point.GetRecordedAt().GetSeconds()
	recordedNanos := point.GetRecordedAt().GetNanos()
	modeKey := locationCaptureModeToKey(point.GetCaptureMode())
	sourceName := strings.TrimSpace(point.GetSourceName())

	var battery sql.NullFloat64
	if point.GetHasBatteryLevel() && isFiniteFloat64(point.GetBatteryLevel()) && point.GetBatteryLevel() >= 0 && point.GetBatteryLevel() <= 100.0 {
		battery = sql.NullFloat64{Float64: point.GetBatteryLevel(), Valid: true}
	}

	return storedLocationPoint{
		contentHash:              locationPointContentHash(recordedUnix, lat, lon, modeKey, sourceName),
		recordedUnix:             recordedUnix,
		recordedNanos:            recordedNanos,
		calendarDate:             calendarDateForUnixSeconds(recordedUnix),
		latitudeDegrees:          lat,
		longitudeDegrees:         lon,
		horizontalAccuracyMeters: hAcc,
		verticalAccuracyMeters:   vAcc,
		captureMode:              modeKey,
		sourceName:               sourceName,
		motionActivity:           strings.TrimSpace(point.GetMotionActivity()),
		batteryLevel:             battery,
		locality:                 strings.TrimSpace(point.GetLocality()),
		country:                  strings.TrimSpace(point.GetCountry()),
		placeName:                strings.TrimSpace(point.GetPlaceName()),
	}, true
}

func filterLocationPointsToTimeWindow(
	points []storedLocationPoint,
	startUTC time.Time,
	endUTC time.Time,
) []storedLocationPoint {
	filtered := make([]storedLocationPoint, 0, len(points))
	for _, pt := range points {
		ts := pt.recordedTimeUTC()
		if ts.Before(startUTC) || ts.After(endUTC) {
			continue
		}
		filtered = append(filtered, pt)
	}
	return filtered
}

func computeLocationSourceComparisonMetrics(
	sourceLabel string,
	chronologicalRawPoints []storedLocationPoint,
	maxAccuracyMeters float64,
) locationSourceComparisonMetrics {
	metrics := locationSourceComparisonMetrics{
		sourceLabel:   sourceLabel,
		rawPointCount: len(chronologicalRawPoints),
		batteryDrain:  computePassiveBatteryDrainSummary(chronologicalRawPoints),
	}
	if len(chronologicalRawPoints) == 0 {
		return metrics
	}

	accuracyFiltered := make([]storedLocationPoint, 0, len(chronologicalRawPoints))
	for _, pt := range chronologicalRawPoints {
		if maxAccuracyMeters > 0 && pt.horizontalAccuracyMeters > maxAccuracyMeters {
			continue
		}
		accuracyFiltered = append(accuracyFiltered, pt)
	}
	metrics.accuracyFilteredPointCount = len(accuracyFiltered)
	if len(accuracyFiltered) == 0 {
		return metrics
	}

	activeHourBuckets := make(map[int64]struct{})
	for _, pt := range accuracyFiltered {
		activeHourBuckets[pt.recordedUnix/3600] = struct{}{}
	}
	metrics.activeHourCount = len(activeHourBuckets)

	deduped, _ := deduplicateTrackPointsByTimestamp(accuracyFiltered)
	metrics.deduplicatedPointCount = len(deduped)
	metrics.firstPointTimeUTC = deduped[0].recordedTimeUTC()
	metrics.lastPointTimeUTC = deduped[len(deduped)-1].recordedTimeUTC()
	metrics.activeSpan = metrics.lastPointTimeUTC.Sub(metrics.firstPointTimeUTC)

	intervals := make([]float64, 0, max(len(deduped)-1, 0))
	steps := make([]float64, 0, max(len(deduped)-1, 0))
	accuracies := make([]float64, 0, len(deduped))

	for idx, pt := range deduped {
		if pt.horizontalAccuracyMeters > 0 {
			accuracies = append(accuracies, pt.horizontalAccuracyMeters)
		}
		if idx == 0 {
			continue
		}
		prev := deduped[idx-1]
		dtSeconds := pt.recordedTimeUTC().Sub(prev.recordedTimeUTC()).Seconds()
		if dtSeconds >= 0 {
			intervals = append(intervals, dtSeconds)
		}
		stepMeters := haversineDistanceMeters(
			prev.latitudeDegrees,
			prev.longitudeDegrees,
			pt.latitudeDegrees,
			pt.longitudeDegrees,
		)
		steps = append(steps, stepMeters)
		metrics.totalDistanceMeters += stepMeters

		if dtSeconds > locationCompareWakeupGapMinimumDurationSeconds &&
			stepMeters > locationCompareWakeupGapMinimumDisplacementMeters {
			metrics.wakeupGapCount++
			if stepMeters > metrics.largestWakeupGap.displacementMeters ||
				(stepMeters == metrics.largestWakeupGap.displacementMeters && dtSeconds > metrics.largestWakeupGap.durationSeconds) {
				metrics.largestWakeupGap = locationWakeupGapObservation{
					displacementMeters:    stepMeters,
					durationSeconds:       dtSeconds,
					previousRecordedAtUTC: prev.recordedTimeUTC(),
					nextRecordedAtUTC:     pt.recordedTimeUTC(),
				}
			}
		}
	}

	if len(intervals) > 0 {
		metrics.medianIntervalSeconds = percentileFloat64(intervals, 0.50)
		metrics.p90IntervalSeconds = percentileFloat64(intervals, 0.90)
	}
	if len(steps) > 0 {
		metrics.medianStepDistanceMeters = percentileFloat64(steps, 0.50)
		metrics.p90StepDistanceMeters = percentileFloat64(steps, 0.90)
	}
	if len(accuracies) > 0 {
		metrics.medianHorizontalAccuracyMeters = percentileFloat64(accuracies, 0.50)
		metrics.hasMedianHorizontalAccuracy = true
	}
	return metrics
}

type normalizedBatteryReading struct {
	recordedAtUTC time.Time
	percent       float64
}

// computePassiveBatteryDrainSummary estimates passive battery drain (% / hr)
// strictly from non-overlapping monotonic discharging intervals
// (battery_next < battery_prev, dt >= 600 s), resetting on any charging
// increase. Both 0..1 normalized fractions and 0..100 Dawarich percentages are
// normalized cleanly into 0..100%.
func computePassiveBatteryDrainSummary(chronologicalRawPoints []storedLocationPoint) locationBatteryDrainSummary {
	type rawReading struct {
		recordedAtUTC time.Time
		value         float64
	}
	rawReadings := make([]rawReading, 0, len(chronologicalRawPoints))
	hasGreaterThanOne := false
	hasFractionalUnit := false
	for _, pt := range chronologicalRawPoints {
		if !pt.batteryLevel.Valid {
			continue
		}
		v := pt.batteryLevel.Float64
		if !isFiniteFloat64(v) || v < 0 || v > 100.0 {
			continue
		}
		if v > 1.0 {
			hasGreaterThanOne = true
		} else if v > 0.0 && v < 1.0 {
			hasFractionalUnit = true
		}
		rawReadings = append(rawReadings, rawReading{
			recordedAtUTC: pt.recordedTimeUTC(),
			value:         v,
		})
	}
	if len(rawReadings) < 2 {
		return locationBatteryDrainSummary{}
	}

	readings := make([]normalizedBatteryReading, 0, len(rawReadings))
	for _, item := range rawReadings {
		pct := item.value
		switch {
		case !hasGreaterThanOne:
			pct = item.value * 100.0
		case hasFractionalUnit && item.value <= 1.0:
			pct = item.value * 100.0
		}
		readings = append(readings, normalizedBatteryReading{
			recordedAtUTC: item.recordedAtUTC,
			percent:       pct,
		})
	}

	anchor := readings[0]
	previous := readings[0]
	var (
		segmentCount         int
		totalDropPercent     float64
		totalDurationSeconds float64
	)

	for _, reading := range readings[1:] {
		if reading.recordedAtUTC.Before(previous.recordedAtUTC) {
			continue
		}
		if reading.percent > previous.percent+locationCompareBatteryLevelComparisonEpsilon {
			// Battery increased (device charging); discard the interrupted
			// segment and start a fresh discharging anchor after charging.
			anchor = reading
			previous = reading
			continue
		}
		previous = reading
		dtSeconds := reading.recordedAtUTC.Sub(anchor.recordedAtUTC).Seconds()
		if reading.percent < anchor.percent-locationCompareBatteryLevelComparisonEpsilon &&
			dtSeconds >= locationCompareBatteryDrainMinimumSegmentSeconds {
			segmentCount++
			totalDropPercent += anchor.percent - reading.percent
			totalDurationSeconds += dtSeconds
			anchor = reading
		}
	}

	if segmentCount < locationCompareBatteryDrainMinimumDischargingCounts || totalDurationSeconds <= 0 {
		return locationBatteryDrainSummary{
			dischargingSegmentCount: segmentCount,
		}
	}
	return locationBatteryDrainSummary{
		dischargingSegmentCount: segmentCount,
		totalDropPercent:        totalDropPercent,
		totalDuration:           time.Duration(math.Round(totalDurationSeconds)) * time.Second,
		drainPercentPerHour:     totalDropPercent / (totalDurationSeconds / 3600.0),
		hasRate:                 true,
	}
}

func percentileFloat64(values []float64, fraction float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	if len(sorted) == 1 || fraction <= 0 {
		return sorted[0]
	}
	if fraction >= 1 {
		return sorted[len(sorted)-1]
	}
	pos := fraction * float64(len(sorted)-1)
	lower := int(math.Floor(pos))
	upper := int(math.Ceil(pos))
	if lower == upper {
		return sorted[lower]
	}
	weight := pos - float64(lower)
	return sorted[lower]*(1-weight) + sorted[upper]*weight
}
