package health

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/health/proto/trawl/health"
	"google.golang.org/protobuf/proto"
)

var healthStatisticSampleTypes = map[contract.HealthStatistic]string{
	contract.HealthStatistic_HEALTH_STATISTIC_STEP_COUNT:                               "HKQuantityTypeIdentifierStepCount",
	contract.HealthStatistic_HEALTH_STATISTIC_ACTIVE_ENERGY_BURNED_KILOCALORIES:        "HKQuantityTypeIdentifierActiveEnergyBurned",
	contract.HealthStatistic_HEALTH_STATISTIC_EXERCISE_MINUTES:                         "HKQuantityTypeIdentifierAppleExerciseTime",
	contract.HealthStatistic_HEALTH_STATISTIC_WALKING_RUNNING_DISTANCE_METERS:          "HKQuantityTypeIdentifierDistanceWalkingRunning",
	contract.HealthStatistic_HEALTH_STATISTIC_FLIGHTS_CLIMBED:                          "HKQuantityTypeIdentifierFlightsClimbed",
	contract.HealthStatistic_HEALTH_STATISTIC_RESTING_HEART_RATE_BEATS_PER_MINUTE:      "HKQuantityTypeIdentifierRestingHeartRate",
	contract.HealthStatistic_HEALTH_STATISTIC_HEART_RATE_VARIABILITY_SDNN_MILLISECONDS: "HKQuantityTypeIdentifierHeartRateVariabilitySDNN",
}

func validateHealthStatisticsWindow(batch *contract.HealthKitExportBatch) error {
	window := batch.GetStatisticsWindow()
	if window == nil {
		return nil
	}
	if batch.GetLogPosition().GetHistorical() {
		return errors.New("statistics_window requires the current log")
	}
	first, err := time.Parse(time.DateOnly, window.FirstCalendarDate)
	if err != nil {
		return errors.New("statistics_window needs a valid first_calendar_date")
	}
	last, err := time.Parse(time.DateOnly, window.LastCalendarDate)
	if err != nil || last.Before(first) {
		return errors.New("statistics_window needs a last_calendar_date on or after first_calendar_date")
	}
	if _, err := time.LoadLocation(window.TimeZoneIdentifier); err != nil || window.TimeZoneIdentifier == "" || window.TimeZoneIdentifier == "Local" {
		return errors.New("statistics_window needs an explicit time_zone_identifier")
	}
	for _, statistic := range window.AuthoritativeStatistics {
		if _, known := healthStatisticSampleTypes[statistic]; !known {
			return errors.New("unknown authoritative Health statistic")
		}
	}
	for index, day := range batch.DailyMetrics {
		if day.CalendarDate < window.FirstCalendarDate || day.CalendarDate > window.LastCalendarDate || day.StatisticsTimeZoneIdentifier != window.TimeZoneIdentifier {
			return fmt.Errorf("daily_metrics[%d] is outside its statistics_window or uses a different time zone", index)
		}
	}
	return nil
}

// An empty statistics query can mean read access was denied. An omission
// removes a field only if the phone confirmed coverage for that quantity.
func mergeDailyHealthStatistics(previous, incoming *contract.HealthDailyMetrics, authoritative []contract.HealthStatistic) *contract.HealthDailyMetrics {
	for _, statistic := range authoritative {
		switch statistic {
		case contract.HealthStatistic_HEALTH_STATISTIC_STEP_COUNT:
			previous.StepCount = nil
		case contract.HealthStatistic_HEALTH_STATISTIC_ACTIVE_ENERGY_BURNED_KILOCALORIES:
			previous.ActiveEnergyBurnedKilocalories = nil
		case contract.HealthStatistic_HEALTH_STATISTIC_EXERCISE_MINUTES:
			previous.ExerciseMinutes = nil
		case contract.HealthStatistic_HEALTH_STATISTIC_WALKING_RUNNING_DISTANCE_METERS:
			previous.WalkingRunningDistanceMeters = nil
		case contract.HealthStatistic_HEALTH_STATISTIC_FLIGHTS_CLIMBED:
			previous.FlightsClimbed = nil
		case contract.HealthStatistic_HEALTH_STATISTIC_RESTING_HEART_RATE_BEATS_PER_MINUTE:
			previous.RestingHeartRateBeatsPerMinute = nil
		case contract.HealthStatistic_HEALTH_STATISTIC_HEART_RATE_VARIABILITY_SDNN_MILLISECONDS:
			previous.HeartRateVariabilitySdnnMilliseconds = nil
		case contract.HealthStatistic_HEALTH_STATISTIC_UNSPECIFIED:
			continue
		}
	}
	if incoming == nil {
		return previous
	}
	priorZone := previous.StatisticsTimeZoneIdentifier
	proto.Merge(previous, incoming)
	if priorZone != incoming.StatisticsTimeZoneIdentifier {
		// A partial refresh while travelling can leave fields calculated in
		// different zones. Do not attribute the entire day to either zone.
		previous.StatisticsTimeZoneIdentifier = incoming.StatisticsTimeZoneIdentifier
		if !proto.Equal(previous, incoming) {
			previous.StatisticsTimeZoneIdentifier = ""
		}
	}
	return previous
}

func hasDailyHealthStatistics(day *contract.HealthDailyMetrics) bool {
	return day.StepCount != nil || day.ActiveEnergyBurnedKilocalories != nil || day.ExerciseMinutes != nil ||
		day.WalkingRunningDistanceMeters != nil || day.FlightsClimbed != nil || day.RestingHeartRateBeatsPerMinute != nil ||
		day.HeartRateVariabilitySdnnMilliseconds != nil
}

func (stats *healthImportStatistics) applyDailyHealthStatistics(ctx context.Context, tx *sql.Tx, batch *contract.HealthKitExportBatch, exportedAt string) error {
	window := batch.GetStatisticsWindow()
	if len(batch.DailyMetrics) == 0 && window == nil {
		return nil
	}
	incoming := make(map[string]*contract.HealthDailyMetrics, len(batch.DailyMetrics))
	first, last := window.GetFirstCalendarDate(), window.GetLastCalendarDate()
	for _, day := range batch.DailyMetrics {
		incoming[day.CalendarDate] = day
		if first == "" || day.CalendarDate < first {
			first = day.CalendarDate
		}
		last = max(last, day.CalendarDate)
	}
	for _, statistic := range window.GetAuthoritativeStatistics() {
		if err := recordStatisticsCoverage(ctx, tx, healthStatisticSampleTypes[statistic], first, last); err != nil {
			return err
		}
	}
	prior, err := (healthDaySelection{afterDate: first, beforeDate: last}).records(ctx, tx, healthRecordKindDailyMetrics)
	if err != nil {
		return err
	}
	for _, stored := range prior {
		date := stored.calendarDate
		if batch.GetLogPosition().GetHistorical() {
			delete(incoming, date)
			continue
		}
		if incoming[date] == nil && len(window.GetAuthoritativeStatistics()) == 0 {
			continue
		}
		incoming[date] = mergeDailyHealthStatistics(stored.record.(*contract.HealthDailyMetrics), incoming[date], window.GetAuthoritativeStatistics())
	}
	zone := time.UTC
	for _, date := range slices.Sorted(maps.Keys(incoming)) {
		day := incoming[date]
		ref := healthRecordReference(healthRecordKindDailyMetrics, date)
		if !hasDailyHealthStatistics(day) {
			removed, err := tx.ExecContext(ctx, "DELETE FROM health_records WHERE reference=?", ref)
			if err != nil {
				return err
			}
			count, err := removed.RowsAffected()
			if err != nil {
				return err
			}
			stats.recordsRemoved += uint64(count)
			continue
		}
		if identifier := day.StatisticsTimeZoneIdentifier; identifier == "" {
			zone = time.UTC
		} else if identifier != zone.String() {
			zone, err = time.LoadLocation(identifier)
			if err != nil {
				return fmt.Errorf("read Health statistics time zone: %w", err)
			}
		}
		start, err := time.ParseInLocation(time.DateOnly, date, zone)
		if err != nil {
			return err
		}
		_, offset := start.Zone()
		added, changed, err := upsertStoredHealthRecord(ctx, tx, ref, healthRecordKindDailyMetrics,
			start.Unix(), start.AddDate(0, 0, 1).Unix()-1, int32(offset), date, day, batch.DeviceName, exportedAt, workoutSourceKindHealthKitBatch)
		if err != nil {
			return err
		}
		if added {
			stats.dailyMetricsAdded++
		} else if changed {
			stats.dailyMetricsUpdated++
		}
	}
	return nil
}

// The raw sample log can trail a statistics refresh. Do not recreate an
// absent daily total by summing stale samples, even if they arrive later.
const healthStatisticsCoverDailySamples = `EXISTS (
 SELECT 1 FROM health_statistics_coverage c
 WHERE c.healthkit_type=health_daily_samples.healthkit_type
 AND health_daily_samples.calendar_date BETWEEN c.first_date AND c.last_date
)`

func recordStatisticsCoverage(ctx context.Context, tx *sql.Tx, healthkitType, first, last string) error {
	if _, err := tx.ExecContext(ctx, `
   INSERT OR REPLACE INTO health_index_changes(reference,calendar_date)
   SELECT 'health:day/' || calendar_date, calendar_date FROM health_daily_samples
   WHERE healthkit_type=? AND calendar_date BETWEEN ? AND ? AND NOT `+healthStatisticsCoverDailySamples, healthkitType, first, last); err != nil {
		return err
	}
	// Keep one range for overlapping refreshes. Gaps in access stay gaps.
	if err := tx.QueryRowContext(ctx, `
   SELECT min(?2,coalesce(min(first_date),?2)),max(?3,coalesce(max(last_date),?3))
   FROM health_statistics_coverage WHERE healthkit_type=?1 AND first_date<=?3 AND last_date>=?2`,
		healthkitType, first, last).Scan(&first, &last); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM health_statistics_coverage WHERE healthkit_type=? AND first_date>=? AND last_date<=?", healthkitType, first, last); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO health_statistics_coverage VALUES(?,?,?)", healthkitType, first, last)
	return err
}
