package health

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	contract "github.com/opentrawl/opentrawl/trawlers/health/proto/trawl/health"
	"github.com/opentrawl/opentrawl/trawlkit"
)

// healthMetricAggregationKind determines whether samples on one day should be
// summed (cumulative totals like steps/energy/distance) or averaged with min/max
// (discrete observations like heart rate, HRV, weight, blood oxygen).
type healthMetricAggregationKind int

const (
	healthMetricAggregationDiscrete healthMetricAggregationKind = iota
	healthMetricAggregationCumulative
	healthMetricAggregationCategory
)

type healthMetricDescriptor struct {
	displayName string
	aggregation healthMetricAggregationKind
	decimals    int
	summaryRank int // lower rank appears earlier in daily rollups (0 = unranked)
}

var knownHealthMetricDescriptors = map[string]healthMetricDescriptor{
	"HKQuantityTypeIdentifierStepCount":                       {displayName: "Steps", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 1},
	"HKQuantityTypeIdentifierDistanceWalkingRunning":          {displayName: "Walking and running distance", aggregation: healthMetricAggregationCumulative, decimals: 2, summaryRank: 2},
	"HKQuantityTypeIdentifierDistanceCycling":                 {displayName: "Cycling distance", aggregation: healthMetricAggregationCumulative, decimals: 2, summaryRank: 3},
	"HKQuantityTypeIdentifierDistanceSwimming":                {displayName: "Swimming distance", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 4},
	"HKQuantityTypeIdentifierActiveEnergyBurned":              {displayName: "Active energy", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 5},
	"HKQuantityTypeIdentifierBasalEnergyBurned":               {displayName: "Resting energy", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 18},
	"HKQuantityTypeIdentifierAppleMoveTime":                   {displayName: "Move time", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 5},
	"HKQuantityTypeIdentifierAppleExerciseTime":               {displayName: "Exercise time", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 6},
	"HKQuantityTypeIdentifierAppleStandTime":                  {displayName: "Stand time", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 19},
	"HKQuantityTypeIdentifierFlightsClimbed":                  {displayName: "Flights climbed", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 7},
	"HKQuantityTypeIdentifierRestingHeartRate":                {displayName: "Resting heart rate", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 8},
	"HKQuantityTypeIdentifierHeartRateVariabilitySDNN":        {displayName: "Heart rate variability (SDNN)", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 9},
	"HKQuantityTypeIdentifierHeartRate":                       {displayName: "Heart rate", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 10},
	"HKQuantityTypeIdentifierWalkingHeartRateAverage":         {displayName: "Walking heart rate average", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 16},
	"HKQuantityTypeIdentifierVO2Max":                          {displayName: "VO2 max", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 11},
	"HKQuantityTypeIdentifierBodyMass":                        {displayName: "Weight", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 12},
	"HKQuantityTypeIdentifierBodyFatPercentage":               {displayName: "Body fat", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 13},
	"HKQuantityTypeIdentifierBodyMassIndex":                   {displayName: "Body mass index", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 20},
	"HKQuantityTypeIdentifierOxygenSaturation":                {displayName: "Blood oxygen (SpO2)", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 14},
	"HKQuantityTypeIdentifierRespiratoryRate":                 {displayName: "Respiratory rate", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 15},
	"HKQuantityTypeIdentifierBloodPressureSystolic":           {displayName: "Blood pressure systolic", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 17},
	"HKQuantityTypeIdentifierBloodPressureDiastolic":          {displayName: "Blood pressure diastolic", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 17},
	"HKQuantityTypeIdentifierBloodGlucose":                    {displayName: "Blood glucose", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 17},
	"HKQuantityTypeIdentifierAppleSleepingWristTemperature":   {displayName: "Sleeping wrist temperature", aggregation: healthMetricAggregationDiscrete, decimals: 2, summaryRank: 21},
	"HKQuantityTypeIdentifierEnvironmentalAudioExposure":      {displayName: "Environmental audio exposure", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 25},
	"HKQuantityTypeIdentifierHeadphoneAudioExposure":          {displayName: "Headphone audio exposure", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 26},
	"HKQuantityTypeIdentifierCyclingPower":                    {displayName: "Cycling power", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 22},
	"HKQuantityTypeIdentifierCyclingCadence":                  {displayName: "Cycling cadence", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 23},
	"HKQuantityTypeIdentifierCyclingSpeed":                    {displayName: "Cycling speed", aggregation: healthMetricAggregationDiscrete, decimals: 1, summaryRank: 24},
	"HKQuantityTypeIdentifierRunningPower":                    {displayName: "Running power", aggregation: healthMetricAggregationDiscrete, decimals: 0, summaryRank: 24},
	"HKQuantityTypeIdentifierDietaryEnergyConsumed":           {displayName: "Dietary energy", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 27},
	"HKQuantityTypeIdentifierDietaryProtein":                  {displayName: "Dietary protein", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 28},
	"HKQuantityTypeIdentifierDietaryCarbohydrates":            {displayName: "Dietary carbohydrates", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 29},
	"HKQuantityTypeIdentifierDietaryFatTotal":                 {displayName: "Dietary fat", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 30},
	"HKQuantityTypeIdentifierDietaryWater":                    {displayName: "Water intake", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 31},
	"HKQuantityTypeIdentifierDietaryCaffeine":                 {displayName: "Caffeine intake", aggregation: healthMetricAggregationCumulative, decimals: 0, summaryRank: 32},
	"HKCategoryTypeIdentifierSleepAnalysis":                   {displayName: "Sleep analysis", aggregation: healthMetricAggregationCategory, summaryRank: 40},
	"HKCategoryTypeIdentifierAppleStandHour":                  {displayName: "Stand hours", aggregation: healthMetricAggregationCategory, summaryRank: 41},
	"HKCategoryTypeIdentifierMindfulSession":                  {displayName: "Mindful session", aggregation: healthMetricAggregationCategory, summaryRank: 42},
	"HKCategoryTypeIdentifierHighHeartRateEvent":              {displayName: "High heart rate event", aggregation: healthMetricAggregationCategory, summaryRank: 43},
	"HKCategoryTypeIdentifierLowHeartRateEvent":               {displayName: "Low heart rate event", aggregation: healthMetricAggregationCategory, summaryRank: 44},
	"HKCategoryTypeIdentifierIrregularHeartRhythmEvent":       {displayName: "Irregular heart rhythm event", aggregation: healthMetricAggregationCategory, summaryRank: 45},
	"HKCategoryTypeIdentifierEnvironmentalAudioExposureEvent": {displayName: "Loud environment event", aggregation: healthMetricAggregationCategory, summaryRank: 46},
	"HKCategoryTypeIdentifierHeadphoneAudioExposureEvent":     {displayName: "Loud headphone audio event", aggregation: healthMetricAggregationCategory, summaryRank: 47},
	"HKCategoryTypeIdentifierAppleWalkingSteadinessEvent":     {displayName: "Walking steadiness event", aggregation: healthMetricAggregationCategory, summaryRank: 48},
}

func describeHealthMetricType(healthkitType string) healthMetricDescriptor {
	if desc, ok := knownHealthMetricDescriptors[healthkitType]; ok {
		return desc
	}
	if strings.HasPrefix(healthkitType, "HKCategoryTypeIdentifier") {
		return healthMetricDescriptor{
			displayName: humanizeHealthKitIdentifier(healthkitType),
			aggregation: healthMetricAggregationCategory,
			summaryRank: 90,
		}
	}
	agg := healthMetricAggregationDiscrete
	lower := strings.ToLower(healthkitType)
	if strings.Contains(lower, "count") ||
		strings.Contains(lower, "distance") ||
		strings.Contains(lower, "energy") ||
		strings.Contains(lower, "dietary") ||
		strings.Contains(lower, "flights") ||
		strings.Contains(lower, "time") ||
		strings.Contains(lower, "strokes") {
		agg = healthMetricAggregationCumulative
	}
	return healthMetricDescriptor{
		displayName: humanizeHealthKitIdentifier(healthkitType),
		aggregation: agg,
		decimals:    1,
		summaryRank: 80,
	}
}

// humanizeHealthKitIdentifier converts identifiers such as
// "HKQuantityTypeIdentifierHeartRateVariabilitySDNN" or
// "HKCategoryValueSleepAnalysisAsleepCore" into readable English.
func humanizeHealthKitIdentifier(identifier string) string {
	trimmed := strings.TrimSpace(identifier)
	for _, prefix := range []string{
		"HKQuantityTypeIdentifier",
		"HKCategoryTypeIdentifier",
		"HKCorrelationTypeIdentifier",
		"HKClinicalTypeIdentifier",
		"HKWorkoutActivityType",
		"HKWorkoutEventType",
		"HKCategoryValueSleepAnalysis",
		"HKCategoryValueAppleStandHour",
		"HKCategoryValueSeverity",
		"HKCategoryValue",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			trimmed = strings.TrimPrefix(trimmed, prefix)
			break
		}
	}
	if trimmed == "" {
		return identifier
	}
	runes := []rune(trimmed)
	var b strings.Builder
	for i, r := range runes {
		if i > 0 {
			prev := runes[i-1]
			nextIsLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsUpper(r) && (unicode.IsLower(prev) || (unicode.IsUpper(prev) && nextIsLower)) {
				b.WriteRune(' ')
			}
		}
		if i == 0 {
			b.WriteRune(unicode.ToUpper(r))
		} else if unicode.IsUpper(r) && ((i+1 < len(runes) && unicode.IsUpper(runes[i+1])) || (i > 0 && unicode.IsUpper(runes[i-1]) && (i+1 == len(runes) || !unicode.IsLower(runes[i+1])))) {
			b.WriteRune(r)
		} else {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// healthMetricCatalogRow describes one metric type present in health_samples.
type healthMetricCatalogRow struct {
	healthkitType string
	displayName   string
	unit          string
	sampleCount   uint64
	firstDate     string
	lastDate      string
	latestRaw     string
	latestNumeric sql.NullFloat64
}

func readHealthMetricCatalog(ctx context.Context, db *sql.DB) ([]healthMetricCatalogRow, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT
			s.healthkit_type,
			SUM(s.sample_count) AS sample_count,
			MIN(s.calendar_date) AS first_date,
			MAX(s.calendar_date) AS last_date,
			COALESCE((SELECT s2.unit FROM health_samples s2 WHERE s2.healthkit_type = s.healthkit_type ORDER BY s2.start_unix DESC LIMIT 1), '') AS latest_unit,
			COALESCE((SELECT s2.raw_value FROM health_samples s2 WHERE s2.healthkit_type = s.healthkit_type ORDER BY s2.start_unix DESC LIMIT 1), '') AS latest_raw,
			(SELECT s2.numeric_value FROM health_samples s2 WHERE s2.healthkit_type = s.healthkit_type ORDER BY s2.start_unix DESC LIMIT 1) AS latest_numeric
		FROM health_daily_samples s
		GROUP BY s.healthkit_type
		ORDER BY sample_count DESC, s.healthkit_type ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var catalog []healthMetricCatalogRow
	for rows.Next() {
		var row healthMetricCatalogRow
		if err := rows.Scan(
			&row.healthkitType,
			&row.sampleCount,
			&row.firstDate,
			&row.lastDate,
			&row.unit,
			&row.latestRaw,
			&row.latestNumeric,
		); err != nil {
			return nil, err
		}
		row.displayName = describeHealthMetricType(row.healthkitType).displayName
		catalog = append(catalog, row)
	}
	return catalog, rows.Err()
}

// resolveHealthMetricTypeQuery matches a user's --type flag (exact HK identifier,
// short suffix, or human phrase like "resting heart rate" / "steps" / "hrv")
// against supported statistics, activity rings, and archived samples.
func resolveHealthMetricTypeQuery(ctx context.Context, db *sql.DB, query string) ([]string, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil, nil
	}
	// Statistics and activity summaries can arrive before sample history.
	rows, err := db.QueryContext(ctx, "SELECT DISTINCT healthkit_type FROM health_daily_samples")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	types := make(map[string]bool, len(knownHealthMetricDescriptors))
	for identifier := range knownHealthMetricDescriptors {
		types[identifier] = true
	}
	for rows.Next() {
		var identifier string
		if err := rows.Scan(&identifier); err != nil {
			return nil, err
		}
		types[identifier] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	lowerQuery := strings.ToLower(trimmed)
	compactQuery := strings.NewReplacer(" ", "", "_", "", "-", "").Replace(lowerQuery)

	var exactMatches, substringMatches []string
	for identifier := range types {
		hkLower := strings.ToLower(identifier)
		dispLower := strings.ToLower(describeHealthMetricType(identifier).displayName)
		shortLower := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(identifier, "HKQuantityTypeIdentifier"), "HKCategoryTypeIdentifier"))
		if hkLower == lowerQuery || dispLower == lowerQuery || shortLower == compactQuery {
			exactMatches = append(exactMatches, identifier)
			continue
		}
		if strings.Contains(hkLower, compactQuery) || strings.Contains(dispLower, lowerQuery) {
			substringMatches = append(substringMatches, identifier)
		}
	}
	if len(exactMatches) > 0 {
		return exactMatches, nil
	}
	return substringMatches, nil
}

// dailySampleMetricAggregate holds one metric's daily SQL aggregate.
type dailySampleMetricAggregate struct {
	calendarDate        string
	healthkitType       string
	sourceRecordKind    healthRecordKind
	unit                string
	sampleCount         int64
	sumValue            sql.NullFloat64
	avgValue            sql.NullFloat64
	minValue            sql.NullFloat64
	maxValue            sql.NullFloat64
	totalDuration       int64
	lastSampleTime      time.Time
	coveredByStatistics bool
}

type healthDaySelection struct {
	afterDate, beforeDate string
	changedAfter          *trawlkit.ArchiveIndexRevision
}

func (days healthDaySelection) predicate() (string, []any) {
	if days.changedAfter != nil {
		return "calendar_date IN (SELECT calendar_date FROM health_index_changes WHERE revision > ? AND calendar_date IS NOT NULL)", []any{*days.changedAfter}
	}
	var where []string
	var args []any
	if days.afterDate != "" {
		where = append(where, "calendar_date >= ?")
		args = append(args, days.afterDate)
	}
	if days.beforeDate != "" {
		where = append(where, "calendar_date <= ?")
		args = append(args, days.beforeDate)
	}
	if len(where) == 0 {
		return "1", nil
	}
	return strings.Join(where, " AND "), args
}

func (days healthDaySelection) records(ctx context.Context, db sqlQueryRunner, kind healthRecordKind) ([]storedHealthRecord, error) {
	predicate, args := days.predicate()
	return readStoredHealthRecords(ctx, db, "WHERE "+predicate+" AND record_kind=? ORDER BY calendar_date DESC, start_unix, reference", append(args, kind)...)
}

func readDailyAggregatesForMetricTypes(
	ctx context.Context, db sqlQueryRunner, healthkitTypes []string, days healthDaySelection,
) ([]dailySampleMetricAggregate, error) {
	predicate, args := days.predicate()
	if len(healthkitTypes) > 0 {
		predicate += " AND healthkit_type IN (" + strings.TrimSuffix(strings.Repeat("?,", len(healthkitTypes)), ",") + ")"
		for _, t := range healthkitTypes {
			args = append(args, t)
		}
	}
	rows, err := db.QueryContext(ctx, `
    SELECT calendar_date, healthkit_type, unit, sample_count, sum_value, average_value, minimum_value, maximum_value, total_seconds,
      newest_start_unix,
      CASE WHEN healthkit_type='HKQuantityTypeIdentifierHeartRate' THEN (
        SELECT utc_offset_seconds FROM health_samples s
        WHERE s.healthkit_type=health_daily_samples.healthkit_type
          AND s.start_unix=health_daily_samples.newest_start_unix
          -- Unary + prevents SQLite from choosing idx_health_samples_type_date
          -- and scanning every heart-rate sample on the day instead of seeking
          -- idx_health_samples_type_start directly.
          AND +s.calendar_date=health_daily_samples.calendar_date LIMIT 1
      ) END, `+healthStatisticsCoverDailySamples+`
    FROM health_daily_samples WHERE `+predicate, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []dailySampleMetricAggregate
	for rows.Next() {
		var row dailySampleMetricAggregate
		var newestStartUnix int64
		var offsetSeconds sql.NullInt32
		if err := rows.Scan(
			&row.calendarDate,
			&row.healthkitType,
			&row.unit,
			&row.sampleCount,
			&row.sumValue,
			&row.avgValue,
			&row.minValue,
			&row.maxValue,
			&row.totalDuration,
			&newestStartUnix,
			&offsetSeconds,
			&row.coveredByStatistics,
		); err != nil {
			return nil, err
		}
		if offsetSeconds.Valid {
			row.lastSampleTime = time.Unix(newestStartUnix, 0).In(time.FixedZone("", int(offsetSeconds.Int32)))
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func dailyMetricsCoversHealthKitType(metrics *contract.HealthDailyMetrics, hkType string) bool {
	if metrics == nil {
		return false
	}
	switch hkType {
	case "HKQuantityTypeIdentifierStepCount":
		return metrics.StepCount != nil
	case "HKQuantityTypeIdentifierActiveEnergyBurned":
		return metrics.ActiveEnergyBurnedKilocalories != nil
	case "HKQuantityTypeIdentifierAppleExerciseTime":
		return metrics.ExerciseMinutes != nil
	case "HKQuantityTypeIdentifierDistanceWalkingRunning":
		return metrics.WalkingRunningDistanceMeters != nil
	case "HKQuantityTypeIdentifierFlightsClimbed":
		return metrics.FlightsClimbed != nil
	case "HKQuantityTypeIdentifierRestingHeartRate":
		return metrics.RestingHeartRateBeatsPerMinute != nil
	case "HKQuantityTypeIdentifierHeartRateVariabilitySDNN":
		return metrics.HeartRateVariabilitySdnnMilliseconds != nil
	default:
		return false
	}
}

func authoritativeDailyMetricAggregate(
	metrics *contract.HealthDailyMetrics,
	hkType string,
) (dailySampleMetricAggregate, bool) {
	if metrics == nil {
		return dailySampleMetricAggregate{}, false
	}
	agg := dailySampleMetricAggregate{
		calendarDate:  metrics.GetCalendarDate(),
		healthkitType: hkType,
	}
	switch hkType {
	case "HKQuantityTypeIdentifierStepCount":
		if metrics.StepCount == nil {
			return dailySampleMetricAggregate{}, false
		}
		v := float64(metrics.GetStepCount())
		agg.unit = "count"
		agg.sumValue = sql.NullFloat64{Float64: v, Valid: true}
		agg.avgValue = agg.sumValue
		return agg, true
	case "HKQuantityTypeIdentifierActiveEnergyBurned":
		if metrics.ActiveEnergyBurnedKilocalories == nil {
			return dailySampleMetricAggregate{}, false
		}
		v := metrics.GetActiveEnergyBurnedKilocalories()
		agg.unit = "kcal"
		agg.sumValue = sql.NullFloat64{Float64: v, Valid: true}
		agg.avgValue = agg.sumValue
		return agg, true
	case "HKQuantityTypeIdentifierAppleExerciseTime":
		if metrics.ExerciseMinutes == nil {
			return dailySampleMetricAggregate{}, false
		}
		v := metrics.GetExerciseMinutes()
		agg.unit = "min"
		agg.sumValue = sql.NullFloat64{Float64: v, Valid: true}
		agg.avgValue = agg.sumValue
		return agg, true
	case "HKQuantityTypeIdentifierDistanceWalkingRunning":
		if metrics.WalkingRunningDistanceMeters == nil {
			return dailySampleMetricAggregate{}, false
		}
		v := metrics.GetWalkingRunningDistanceMeters()
		agg.unit = "m"
		agg.sumValue = sql.NullFloat64{Float64: v, Valid: true}
		agg.avgValue = agg.sumValue
		return agg, true
	case "HKQuantityTypeIdentifierFlightsClimbed":
		if metrics.FlightsClimbed == nil {
			return dailySampleMetricAggregate{}, false
		}
		v := float64(metrics.GetFlightsClimbed())
		agg.unit = "count"
		agg.sumValue = sql.NullFloat64{Float64: v, Valid: true}
		agg.avgValue = agg.sumValue
		return agg, true
	case "HKQuantityTypeIdentifierRestingHeartRate":
		if metrics.RestingHeartRateBeatsPerMinute == nil {
			return dailySampleMetricAggregate{}, false
		}
		v := metrics.GetRestingHeartRateBeatsPerMinute()
		agg.unit = "count/min"
		agg.avgValue = sql.NullFloat64{Float64: v, Valid: true}
		agg.minValue = agg.avgValue
		agg.maxValue = agg.avgValue
		return agg, true
	case "HKQuantityTypeIdentifierHeartRateVariabilitySDNN":
		if metrics.HeartRateVariabilitySdnnMilliseconds == nil {
			return dailySampleMetricAggregate{}, false
		}
		v := metrics.GetHeartRateVariabilitySdnnMilliseconds()
		agg.unit = "ms"
		agg.avgValue = sql.NullFloat64{Float64: v, Valid: true}
		agg.minValue = agg.avgValue
		agg.maxValue = agg.avgValue
		return agg, true
	default:
		return dailySampleMetricAggregate{}, false
	}
}

func activityRingAggregate(summary *contract.HealthActivitySummary, healthkitType string) (dailySampleMetricAggregate, bool) {
	if summary == nil {
		return dailySampleMetricAggregate{}, false
	}
	var total *float64
	var unit string
	switch healthkitType {
	case "HKQuantityTypeIdentifierActiveEnergyBurned":
		total, unit = summary.ActiveEnergyBurnedKilocalories, "kcal"
	case "HKQuantityTypeIdentifierAppleExerciseTime":
		total, unit = summary.AppleExerciseTimeMinutes, "min"
	case "HKQuantityTypeIdentifierAppleMoveTime":
		total, unit = summary.AppleMoveTimeMinutes, "min"
	case "HKCategoryTypeIdentifierAppleStandHour":
		total, unit = summary.AppleStandHours, "h"
	}
	if total == nil {
		return dailySampleMetricAggregate{}, false
	}
	return dailySampleMetricAggregate{
		calendarDate:  summary.CalendarDate,
		healthkitType: healthkitType,
		unit:          unit,
		sumValue:      sql.NullFloat64{Float64: *total, Valid: true},
	}, true
}

// Prefer activity rings, then source-priority statistics, over raw sample sums.
// Devices can observe the same activity, and travel can shift calendar dates.
func readDailyAggregatesWithAuthoritativeMetrics(
	ctx context.Context,
	db *sql.DB,
	healthkitTypes []string,
	afterDate string,
	beforeDate string,
	limit int,
) ([]dailySampleMetricAggregate, error) {
	days := healthDaySelection{afterDate: afterDate, beforeDate: beforeDate}
	rawAggs, err := readDailyAggregatesForMetricTypes(ctx, db, healthkitTypes, days)
	if err != nil {
		return nil, err
	}
	dailyRecords, err := days.records(ctx, db, healthRecordKindDailyMetrics)
	if err != nil {
		return nil, err
	}
	type dayTypeKey struct {
		date   string
		hkType string
	}
	merged := make(map[dayTypeKey]dailySampleMetricAggregate, len(rawAggs))
	for _, agg := range rawAggs {
		merged[dayTypeKey{date: agg.calendarDate, hkType: agg.healthkitType}] = agg
	}
	rings, err := days.records(ctx, db, healthRecordKindActivitySummary)
	if err != nil {
		return nil, err
	}
	for _, stored := range append(dailyRecords, rings...) {
		for _, hkType := range healthkitTypes {
			var agg dailySampleMetricAggregate
			var ok bool
			switch record := stored.record.(type) {
			case *contract.HealthDailyMetrics:
				agg, ok = authoritativeDailyMetricAggregate(record, hkType)
			case *contract.HealthActivitySummary:
				agg, ok = activityRingAggregate(record, hkType)
			}
			if ok {
				key := dayTypeKey{date: stored.calendarDate, hkType: hkType}
				agg.sourceRecordKind = stored.kind
				merged[key] = agg
			}
		}
	}
	out := make([]dailySampleMetricAggregate, 0, len(merged))
	for _, agg := range merged {
		if agg.coveredByStatistics {
			continue
		}
		out = append(out, agg)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].calendarDate != out[j].calendarDate {
			return out[i].calendarDate > out[j].calendarDate
		}
		return out[i].healthkitType < out[j].healthkitType
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func formatDailyMetricAggregateValue(agg dailySampleMetricAggregate) string {
	text := formatDailyMetricMeasurement(agg)
	if !agg.lastSampleTime.IsZero() {
		text += " · last sample " + agg.lastSampleTime.Format("15:04 -07:00")
	}
	return text
}

func formatDailyMetricMeasurement(agg dailySampleMetricAggregate) string {
	desc := describeHealthMetricType(agg.healthkitType)
	unit := normalizeMetricDisplayUnit(agg.healthkitType, agg.unit)

	switch desc.aggregation {
	case healthMetricAggregationCumulative:
		if !agg.sumValue.Valid {
			return fmt.Sprintf("%d samples", agg.sampleCount)
		}
		val := agg.sumValue.Float64
		if agg.healthkitType == "HKQuantityTypeIdentifierOxygenSaturation" || agg.healthkitType == "HKQuantityTypeIdentifierBodyFatPercentage" {
			return formatPercentageSampleValue(val, agg.unit, desc.decimals)
		}
		if unit == "" || unit == "count" {
			return formatMetricNumber(val, desc.decimals)
		}
		return formatMetricNumber(val, desc.decimals) + " " + unit

	case healthMetricAggregationDiscrete:
		if !agg.avgValue.Valid {
			return fmt.Sprintf("%d samples", agg.sampleCount)
		}
		if agg.healthkitType == "HKQuantityTypeIdentifierOxygenSaturation" || agg.healthkitType == "HKQuantityTypeIdentifierBodyFatPercentage" {
			avgText := formatPercentageSampleValue(agg.avgValue.Float64, agg.unit, desc.decimals)
			if agg.sampleCount > 1 && agg.minValue.Valid && agg.maxValue.Valid && math.Abs(agg.maxValue.Float64-agg.minValue.Float64) > 0.001 {
				return fmt.Sprintf("%s avg (%s–%s)",
					avgText,
					formatPercentageSampleValue(agg.minValue.Float64, agg.unit, desc.decimals),
					formatPercentageSampleValue(agg.maxValue.Float64, agg.unit, desc.decimals))
			}
			return avgText
		}
		unitSuffix := ""
		if unit != "" && unit != "count" {
			unitSuffix = " " + unit
		}
		if agg.sampleCount == 1 || !agg.minValue.Valid || !agg.maxValue.Valid || math.Abs(agg.maxValue.Float64-agg.minValue.Float64) < 0.05 {
			return formatMetricNumber(agg.avgValue.Float64, desc.decimals) + unitSuffix
		}
		return fmt.Sprintf("%s%s avg (%s–%s)",
			formatMetricNumber(agg.avgValue.Float64, desc.decimals),
			unitSuffix,
			formatMetricNumber(agg.minValue.Float64, desc.decimals),
			formatMetricNumber(agg.maxValue.Float64, desc.decimals),
		)

	case healthMetricAggregationCategory:
		if agg.healthkitType == "HKCategoryTypeIdentifierAppleStandHour" && agg.sumValue.Valid && agg.unit == "h" {
			return formatMetricNumber(agg.sumValue.Float64, 0) + " h"
		}
		if agg.totalDuration > 0 {
			return healthDurationText(time.Duration(agg.totalDuration)*time.Second) + fmt.Sprintf(" (%d events)", agg.sampleCount)
		}
		return fmt.Sprintf("%d events", agg.sampleCount)
	default:
		return fmt.Sprintf("%d samples", agg.sampleCount)
	}
}

func formatPercentageSampleValue(val float64, unit string, decimals int) string {
	// Apple Health stores OxygenSaturation and BodyFatPercentage as fractions
	// (0.98 for 98%) with unit "%".
	if strings.TrimSpace(unit) == "%" && val > 0 && val <= 1.0 {
		val *= 100
	}
	return formatMetricNumber(val, decimals) + "%"
}

func normalizeMetricDisplayUnit(healthkitType, unit string) string {
	trimmed := strings.TrimSpace(unit)
	if trimmed == "count/min" {
		if healthkitType == "HKQuantityTypeIdentifierRespiratoryRate" {
			return "breaths/min"
		}
		return "bpm"
	}
	return normalizeDisplayUnit(trimmed)
}

func normalizeDisplayUnit(unit string) string {
	trimmed := strings.TrimSpace(unit)
	switch trimmed {
	case "count/min":
		return "bpm"
	case "Cal":
		return "kcal"
	case "count":
		return ""
	default:
		return trimmed
	}
}

func formatMetricNumber(val float64, decimals int) string {
	if decimals == 0 {
		return strconv.FormatInt(int64(math.Round(val)), 10)
	}
	return strconv.FormatFloat(val, 'f', decimals, 64)
}

// sleepNightRollup aggregates all sleep stage samples ending on one local night.
type sleepNightRollup struct {
	calendarDate   string
	bedtimeUnix    int64
	wakeUnix       int64
	utcOffset      int32
	wakeUTCOffset  int32
	deviceTimeZone bool
	totalAsleep    time.Duration
	coreDuration   time.Duration
	deepDuration   time.Duration
	remDuration    time.Duration
	awakeDuration  time.Duration
	inBedDuration  time.Duration
	stageCount     int
	sources        []string
	stages         []storedHealthRecord
}

type sleepTimeInterval struct {
	startUnix int64
	endUnix   int64
}

// unionSleepIntervalDuration returns the total time covered by intervals,
// counting every overlapping second at most once across Watch/iPhone sources.
func unionSleepIntervalDuration(intervals []sleepTimeInterval) time.Duration {
	if len(intervals) == 0 {
		return 0
	}
	sorted := append([]sleepTimeInterval(nil), intervals...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].startUnix != sorted[j].startUnix {
			return sorted[i].startUnix < sorted[j].startUnix
		}
		return sorted[i].endUnix < sorted[j].endUnix
	})
	var totalSeconds int64
	openStart := sorted[0].startUnix
	openEnd := sorted[0].endUnix
	for _, iv := range sorted[1:] {
		if iv.endUnix <= iv.startUnix {
			continue
		}
		if iv.startUnix <= openEnd {
			if iv.endUnix > openEnd {
				openEnd = iv.endUnix
			}
		} else {
			if openEnd > openStart {
				totalSeconds += openEnd - openStart
			}
			openStart = iv.startUnix
			openEnd = iv.endUnix
		}
	}
	if openEnd > openStart {
		totalSeconds += openEnd - openStart
	}
	return time.Duration(totalSeconds) * time.Second
}

func buildSleepNightRollups(ctx context.Context, db sqlQueryRunner, days healthDaySelection) ([]sleepNightRollup, error) {
	stages, err := days.records(ctx, db, healthRecordKindSleepSession)
	if err != nil {
		return nil, err
	}
	type nightAccumulator struct {
		rollup        sleepNightRollup
		sourceSeen    map[string]struct{}
		stagedSources map[string]struct{}
		entries       []struct {
			source string
			stage  contract.HealthSleepStage
			iv     sleepTimeInterval
		}
	}
	byNight := make(map[string]*nightAccumulator)
	for _, stored := range stages {
		session, ok := stored.record.(*contract.HealthSleepSession)
		if !ok || stored.endUnix <= stored.startUnix {
			continue
		}
		nightDate := stored.calendarDate
		acc := byNight[nightDate]
		if acc == nil {
			acc = &nightAccumulator{
				rollup: sleepNightRollup{
					calendarDate:  nightDate,
					bedtimeUnix:   stored.startUnix,
					wakeUnix:      stored.endUnix,
					utcOffset:     stored.utcOffsetSeconds,
					wakeUTCOffset: stored.utcOffsetSeconds,
				},
				sourceSeen:    map[string]struct{}{},
				stagedSources: map[string]struct{}{},
			}
			byNight[nightDate] = acc
		}
		if stored.startUnix < acc.rollup.bedtimeUnix {
			acc.rollup.bedtimeUnix = stored.startUnix
		}
		if stored.endUnix > acc.rollup.wakeUnix {
			acc.rollup.wakeUnix = stored.endUnix
			acc.rollup.wakeUTCOffset = stored.utcOffsetSeconds
		}
		acc.rollup.deviceTimeZone = acc.rollup.deviceTimeZone || session.GetUtcOffsetFromDeviceTimeZone()
		src := strings.TrimSpace(session.GetSourceName())
		stage := session.GetSleepStage()
		if stage == contract.HealthSleepStage_HEALTH_SLEEP_STAGE_ASLEEP_CORE ||
			stage == contract.HealthSleepStage_HEALTH_SLEEP_STAGE_ASLEEP_DEEP ||
			stage == contract.HealthSleepStage_HEALTH_SLEEP_STAGE_ASLEEP_REM {
			acc.stagedSources[src] = struct{}{}
		}
		acc.entries = append(acc.entries, struct {
			source string
			stage  contract.HealthSleepStage
			iv     sleepTimeInterval
		}{
			source: src,
			stage:  stage,
			iv:     sleepTimeInterval{startUnix: stored.startUnix, endUnix: stored.endUnix},
		})
		acc.rollup.stageCount++
		acc.rollup.stages = append(acc.rollup.stages, stored)
		if src != "" {
			if _, dup := acc.sourceSeen[src]; !dup {
				acc.sourceSeen[src] = struct{}{}
				acc.rollup.sources = append(acc.rollup.sources, src)
			}
		}
	}
	nights := make([]sleepNightRollup, 0, len(byNight))
	for _, acc := range byNight {
		hasStaged := len(acc.stagedSources) > 0
		var inBedIVs, awakeIVs, coreIVs, deepIVs, remIVs, asleepIVs []sleepTimeInterval
		for _, entry := range acc.entries {
			if hasStaged && entry.stage != contract.HealthSleepStage_HEALTH_SLEEP_STAGE_IN_BED {
				if _, ok := acc.stagedSources[entry.source]; !ok {
					continue
				}
			}
			switch entry.stage {
			case contract.HealthSleepStage_HEALTH_SLEEP_STAGE_IN_BED:
				inBedIVs = append(inBedIVs, entry.iv)
			case contract.HealthSleepStage_HEALTH_SLEEP_STAGE_AWAKE:
				awakeIVs = append(awakeIVs, entry.iv)
			case contract.HealthSleepStage_HEALTH_SLEEP_STAGE_ASLEEP_CORE:
				coreIVs = append(coreIVs, entry.iv)
				asleepIVs = append(asleepIVs, entry.iv)
			case contract.HealthSleepStage_HEALTH_SLEEP_STAGE_ASLEEP_DEEP:
				deepIVs = append(deepIVs, entry.iv)
				asleepIVs = append(asleepIVs, entry.iv)
			case contract.HealthSleepStage_HEALTH_SLEEP_STAGE_ASLEEP_REM:
				remIVs = append(remIVs, entry.iv)
				asleepIVs = append(asleepIVs, entry.iv)
			case contract.HealthSleepStage_HEALTH_SLEEP_STAGE_ASLEEP_UNSPECIFIED,
				contract.HealthSleepStage_HEALTH_SLEEP_STAGE_UNSPECIFIED:
				asleepIVs = append(asleepIVs, entry.iv)
			}
		}
		acc.rollup.inBedDuration = unionSleepIntervalDuration(inBedIVs)
		acc.rollup.awakeDuration = unionSleepIntervalDuration(awakeIVs)
		acc.rollup.coreDuration = unionSleepIntervalDuration(coreIVs)
		acc.rollup.deepDuration = unionSleepIntervalDuration(deepIVs)
		acc.rollup.remDuration = unionSleepIntervalDuration(remIVs)
		acc.rollup.totalAsleep = unionSleepIntervalDuration(asleepIVs)
		sort.Strings(acc.rollup.sources)
		nights = append(nights, acc.rollup)
	}
	sort.Slice(nights, func(i, j int) bool {
		return nights[i].calendarDate > nights[j].calendarDate
	})
	return nights, nil
}

// dailyHealthDayRollup merges all health signals for one local calendar date:
// HealthDailyMetrics (iOS batches), HealthActivitySummary (Apple Watch rings),
// SQL daily rollups from health_samples, sleep night total, and workouts.
type dailyHealthDayRollup struct {
	calendarDate    string
	dailyMetrics    *contract.HealthDailyMetrics
	activitySummary *contract.HealthActivitySummary
	sampleMetrics   []dailySampleMetricAggregate
	sleepNight      *sleepNightRollup
	workouts        []storedHealthRecord
}

func buildDailyHealthRollups(ctx context.Context, db sqlQueryRunner, selection healthDaySelection) ([]dailyHealthDayRollup, error) {
	byDate := make(map[string]*dailyHealthDayRollup)
	ensureDay := func(date string) *dailyHealthDayRollup {
		if !healthCalendarDatePattern.MatchString(date) {
			return nil
		}
		day := byDate[date]
		if day == nil {
			day = &dailyHealthDayRollup{calendarDate: date}
			byDate[date] = day
		}
		return day
	}

	// 1. Explicit iOS HealthDailyMetrics records.
	dailyMetricRecords, err := selection.records(ctx, db, healthRecordKindDailyMetrics)
	if err != nil {
		return nil, err
	}
	for _, stored := range dailyMetricRecords {
		metrics, ok := stored.record.(*contract.HealthDailyMetrics)
		if !ok {
			continue
		}
		if day := ensureDay(metrics.GetCalendarDate()); day != nil {
			day.dailyMetrics = metrics
		}
	}

	// 2. Apple Watch ActivitySummary ring records.
	activityRecords, err := selection.records(ctx, db, healthRecordKindActivitySummary)
	if err != nil {
		return nil, err
	}
	for _, stored := range activityRecords {
		summary, ok := stored.record.(*contract.HealthActivitySummary)
		if !ok {
			continue
		}
		if day := ensureDay(summary.GetCalendarDate()); day != nil {
			day.activitySummary = summary
			// Statistics follow the device calendar. Rings follow Apple's
			// activity date, which can differ while travelling.
			if day.dailyMetrics != nil {
				if summary.ActiveEnergyBurnedKilocalories != nil {
					day.dailyMetrics.ActiveEnergyBurnedKilocalories = nil
				}
				if summary.AppleExerciseTimeMinutes != nil {
					day.dailyMetrics.ExerciseMinutes = nil
				}
			}
		}
	}

	// 3. Daily sample aggregates from health_samples (excluding sleep/stand hour noise).
	sampleAggs, err := readDailyAggregatesForMetricTypes(ctx, db, nil, selection)
	if err != nil {
		return nil, err
	}
	for _, agg := range sampleAggs {
		if agg.coveredByStatistics || agg.healthkitType == "HKCategoryTypeIdentifierSleepAnalysis" || agg.healthkitType == "HKCategoryTypeIdentifierAppleStandHour" {
			continue
		}
		if day := ensureDay(agg.calendarDate); day != nil {
			if _, covered := activityRingAggregate(day.activitySummary, agg.healthkitType); covered {
				continue
			}
			day.sampleMetrics = append(day.sampleMetrics, agg)
		}
	}

	// 4. Sleep nights.
	sleepNights, err := buildSleepNightRollups(ctx, db, selection)
	if err != nil {
		return nil, err
	}
	for i := range sleepNights {
		if day := ensureDay(sleepNights[i].calendarDate); day != nil {
			day.sleepNight = &sleepNights[i]
		}
	}

	// 5. Workouts.
	workouts, err := selection.records(ctx, db, healthRecordKindWorkout)
	if err != nil {
		return nil, err
	}
	for _, workout := range workouts {
		date := workout.calendarDate
		if date == "" {
			date = localCalendarDateForUnixAndOffset(workout.startUnix, workout.utcOffsetSeconds)
		}
		if day := ensureDay(date); day != nil {
			day.workouts = append(day.workouts, workout)
		}
	}

	days := make([]dailyHealthDayRollup, 0, len(byDate))
	for _, day := range byDate {
		sort.Slice(day.sampleMetrics, func(i, j int) bool {
			leftRank := describeHealthMetricType(day.sampleMetrics[i].healthkitType).summaryRank
			rightRank := describeHealthMetricType(day.sampleMetrics[j].healthkitType).summaryRank
			if leftRank != rightRank {
				return leftRank < rightRank
			}
			return day.sampleMetrics[i].healthkitType < day.sampleMetrics[j].healthkitType
		})
		days = append(days, *day)
	}
	sort.Slice(days, func(i, j int) bool {
		return days[i].calendarDate > days[j].calendarDate
	})
	return days, nil
}

// storedNotableCategoryEvent represents one rare discrete HKCategoryType sample
// read from health_samples for indexing and opening.
type storedNotableCategoryEvent struct {
	reference        string
	healthkitType    string
	calendarDate     string
	startUnix        int64
	endUnix          int64
	utcOffsetSeconds int32
	deviceTimeZone   bool
	rawValue         string
	sourceName       string
	sourceVersion    string
	device           string
	metadataJSON     string
}

func readNotableCategoryEvents(ctx context.Context, db sqlQueryRunner, reference string, changedAfter *trawlkit.ArchiveIndexRevision) ([]storedNotableCategoryEvent, error) {
	query := `
		SELECT event_reference, healthkit_type, calendar_date, start_unix, end_unix, utc_offset_seconds,
		       raw_value, source_name, source_version, device, metadata_json, utc_offset_from_device_time_zone
		FROM health_samples
		WHERE event_reference IS NOT NULL`
	var args []any
	if reference != "" {
		query += " AND event_reference=?"
		args = append(args, reference)
	}
	if changedAfter != nil {
		query += " AND event_reference IN (SELECT reference FROM health_index_changes WHERE revision>? AND reference GLOB 'health:event/*')"
		args = append(args, *changedAfter)
	}
	query += " ORDER BY start_unix ASC"
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var events []storedNotableCategoryEvent
	for rows.Next() {
		var event storedNotableCategoryEvent
		if err := rows.Scan(
			&event.reference,
			&event.healthkitType,
			&event.calendarDate,
			&event.startUnix,
			&event.endUnix,
			&event.utcOffsetSeconds,
			&event.rawValue,
			&event.sourceName,
			&event.sourceVersion,
			&event.device,
			&event.metadataJSON,
			&event.deviceTimeZone,
		); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	return events, rows.Err()
}
