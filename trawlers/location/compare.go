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

	locationCompareBatteryDrainMinimumSegmentSeconds    = 600.0
	locationCompareBatteryDrainMinimumDischargingCounts = 2
	locationCompareBatteryLevelComparisonEpsilon        = 1e-6
)

type locationSourceComparisonOptions struct {
	afterUTC            time.Time
	beforeUTC           time.Time
	accuracy            locationTrackAccuracyFilter
	dawarichCSVFilePath string
}

type locationBatteryDrainSummary struct {
	dischargingSegmentCount int
	totalDropPercent        float64
	totalDuration           time.Duration
	drainPercentPerHour     float64
	hasRate                 bool
}

type locationSourceComparisonMetrics struct {
	locationTrackStatistics
	activeHourCount                int
	medianHorizontalAccuracyMeters float64
	hasMedianHorizontalAccuracy    bool
	batteryDrain                   locationBatteryDrainSummary
}

type locationSourceComparisonReport struct {
	requestedAfterUTC          time.Time
	requestedBeforeUTC         time.Time
	accuracy                   locationTrackAccuracyFilter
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
	passivePoints, err := readLocationTrackWindow(ctx, db, locationCaptureModeKeyPassive, opts.afterUTC, opts.beforeUTC)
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
		dawarichPoints, err = readLocationTrackWindow(ctx, db, locationCaptureModeKeyDawarich, opts.afterUTC, opts.beforeUTC)
		if err != nil {
			return locationSourceComparisonReport{}, err
		}
	}

	report := locationSourceComparisonReport{
		requestedAfterUTC:         opts.afterUTC,
		requestedBeforeUTC:        opts.beforeUTC,
		accuracy:                  opts.accuracy,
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

	report.passiveMetrics = computeLocationSourceComparisonMetrics(passiveEvaluated, opts.accuracy)
	report.dawarichMetrics = computeLocationSourceComparisonMetrics(dawarichEvaluated, opts.accuracy)
	return report, nil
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
		stored, ok := storedLocationPointFromProto(point)
		if !ok {
			return nil
		}
		if !afterUTC.IsZero() && stored.recordedTimeUTC().Before(afterUTC) {
			return nil
		}
		if !beforeUTC.IsZero() && stored.recordedTimeUTC().After(beforeUTC) {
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

func computeLocationSourceComparisonMetrics(raw []storedLocationPoint, filter locationTrackAccuracyFilter) locationSourceComparisonMetrics {
	metrics := locationSourceComparisonMetrics{batteryDrain: computePassiveBatteryDrainSummary(raw)}
	segments, stats := deriveLocationTrack(raw, filter)
	metrics.locationTrackStatistics = stats
	activeHourBuckets := make(map[int64]struct{})
	accuracies := make([]float64, 0, stats.exportedPointCount)
	for _, segment := range segments {
		for _, point := range segment {
			activeHourBuckets[point.recordedUnix/3600] = struct{}{}
			if point.horizontalAccuracyMeters.Valid {
				accuracies = append(accuracies, point.horizontalAccuracyMeters.Float64)
			}
		}
	}
	metrics.activeHourCount = len(activeHourBuckets)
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

// The shared importer normalises both Dawarich and phone battery levels to
// fractions. These readings describe the whole device, including other apps.
func computePassiveBatteryDrainSummary(chronologicalRawPoints []storedLocationPoint) locationBatteryDrainSummary {
	var readings []normalizedBatteryReading
	for _, pt := range chronologicalRawPoints {
		if pt.batteryLevel.Valid {
			readings = append(readings, normalizedBatteryReading{
				recordedAtUTC: pt.recordedTimeUTC(),
				percent:       pt.batteryLevel.Float64 * 100,
			})
		}
	}
	if len(readings) < 2 {
		return locationBatteryDrainSummary{}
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
