package location

import (
	"context"
	"database/sql"
	"regexp"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
)

// Restrict reconciliation to the identifiers emitted for CLVisit observations.
// Other sources own the meaning of their identifiers.
var coreLocationVisitIdentifier = regexp.MustCompile(`^visit-[0-9]+-(?:[0-9]+-([0-9a-f]{32})|-?[0-9]+\.[0-9]{5}--?[0-9]+\.[0-9]{5})$`)

func sameCoreLocationVisit(open, completed storedLocationVisit) bool {
	arrivalID := coreLocationVisitIdentifier.FindStringSubmatch(open.visitIdentifier)
	departureID := coreLocationVisitIdentifier.FindStringSubmatch(completed.visitIdentifier)
	if arrivalID == nil || departureID == nil ||
		(arrivalID[1] != "" && departureID[1] != "" && arrivalID[1] != departureID[1]) ||
		open.deviceName == "" || open.deviceName != completed.deviceName || open.sourceName != completed.sourceName ||
		!completed.hasCompletedDeparture() || completed.departureUnix <= open.arrivalUnix {
		return false
	}
	// A revised arrival can move by one second, including submillisecond
	// rounding. Require overlapping reported accuracy circles as well.
	delta := open.visit.GetArrivalAt().AsTime().Sub(completed.visit.GetArrivalAt().AsTime()).Abs()
	return delta <= time.Second+time.Millisecond && open.horizontalAccuracyMeters.Valid && completed.horizontalAccuracyMeters.Valid &&
		open.horizontalAccuracyMeters.Float64 >= 0 && completed.horizontalAccuracyMeters.Float64 >= 0 &&
		haversineDistanceMeters(open.latitudeDegrees, open.longitudeDegrees, completed.latitudeDegrees, completed.longitudeDegrees) <= open.horizontalAccuracyMeters.Float64+completed.horizontalAccuracyMeters.Float64
}

// Resolve complementary observations after the entire import, independent of
// delivery order. Leave ambiguous observations separate. Source batches remain
// immutable, and both links resolve to the visit that first recorded arrival.
func reconcileLocationVisits(ctx context.Context, db *sql.DB) (uint64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	arrivals, err := readStoredLocationVisits(ctx, tx, "WHERE departure_unix=0 AND visit_identifier LIKE 'visit-%'")
	if err != nil {
		return 0, err
	}
	type visitPair struct{ arrival, completion storedLocationVisit }
	var pairs []visitPair
	matches := make(map[string]int)
	for _, arrival := range arrivals {
		candidates, err := readStoredLocationVisits(ctx, tx, "WHERE arrival_unix BETWEEN ? AND ? AND departure_unix > arrival_unix", arrival.arrivalUnix-1, arrival.arrivalUnix+1)
		if err != nil {
			return 0, err
		}
		for _, completion := range candidates {
			if sameCoreLocationVisit(arrival, completion) {
				pairs = append(pairs, visitPair{arrival, completion})
				matches[arrival.visitKey]++
				matches[completion.visitKey]++
			}
		}
	}
	changedDates := make(changedLocationDates)
	var merged uint64
	for _, pair := range pairs {
		arrival, completion := pair.arrival, pair.completion
		if matches[arrival.visitKey] != 1 || matches[completion.visitKey] != 1 {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO location_visit_reports(report_key,visit_key) VALUES(?,?)", completion.visitKey, arrival.visitKey); err != nil {
			return 0, err
		}
		if _, _, err := upsertLocationVisitRow(ctx, tx, changedDates, completion.visit, completion.deviceName); err != nil {
			return 0, err
		}
		ref := completion.canonicalReference()
		if _, err := tx.ExecContext(ctx, "DELETE FROM location_visits WHERE visit_key=?", completion.visitKey); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM location_search WHERE reference=?", ref); err != nil {
			return 0, err
		}
		if err := trawlkit.RecordArchiveIndexChange(ctx, tx, trawlkit.NewCanonicalArchiveRecordReference(ref), true); err != nil {
			return 0, err
		}
		changedDates[completion.calendarDate] = struct{}{}
		merged++
	}
	if err := refreshLocationDailySearchIndex(ctx, tx, changedDates); err != nil {
		return 0, err
	}
	return merged, tx.Commit()
}
