package location

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
)

// locationDailyRollup summarizes one calendar day of archived points and
// visits so daily listings, `trawl open location:day/YYYY-MM-DD`, and core
// index.db expose bounded human-readable facts without indexing raw GPS ticks.
type locationDailyRollup struct {
	calendarDate string
	locationTrackSelectionCounts
	filteredPointCount uint64
	locationTrackCoverage
	hasBounds           bool
	minLatitudeDegrees  float64
	maxLatitudeDegrees  float64
	minLongitudeDegrees float64
	maxLongitudeDegrees float64
	firstPointUnix      int64
	lastPointUnix       int64
	captureModes        []locationCaptureModeKey
	sources             []string
	places              []string
	localities          []string
	countries           []string
	visits              []storedLocationVisit
}

func (d locationDailyRollup) primaryPlaceHeadline() string {
	var parts []string
	if len(d.localities) > 0 {
		limit := min(len(d.localities), 3)
		parts = append(parts, strings.Join(d.localities[:limit], ", "))
	} else if len(d.places) > 0 {
		limit := min(len(d.places), 2)
		parts = append(parts, strings.Join(d.places[:limit], ", "))
	}
	if len(d.countries) > 0 {
		limit := min(len(d.countries), 2)
		countryText := strings.Join(d.countries[:limit], ", ")
		if len(parts) == 0 || !strings.Contains(parts[0], countryText) {
			parts = append(parts, countryText)
		}
	}
	return strings.Join(parts, " · ")
}

type dailyRollupAccumulator struct {
	rollup      locationDailyRollup
	modeSet     map[locationCaptureModeKey]struct{}
	sourceSet   map[string]struct{}
	placeSet    map[string]struct{}
	localitySet map[string]struct{}
	countrySet  map[string]struct{}

	previousPoint storedLocationPoint
	pendingPoint  storedLocationPoint
	segments      locationSourceSegments
}

func newDailyRollupAccumulator(calendarDate string) *dailyRollupAccumulator {
	return &dailyRollupAccumulator{
		rollup: locationDailyRollup{
			calendarDate:        calendarDate,
			minLatitudeDegrees:  math.MaxFloat64,
			maxLatitudeDegrees:  -math.MaxFloat64,
			minLongitudeDegrees: math.MaxFloat64,
			maxLongitudeDegrees: -math.MaxFloat64,
		},
		segments:    make(locationSourceSegments),
		modeSet:     map[locationCaptureModeKey]struct{}{},
		sourceSet:   map[string]struct{}{},
		placeSet:    map[string]struct{}{},
		localitySet: map[string]struct{}{},
		countrySet:  map[string]struct{}{},
	}
}

func (acc *dailyRollupAccumulator) addCoordinate(lat, lon float64) {
	if !isValidLocationCoordinates(lat, lon) || isNullIslandCoordinate(lat, lon) {
		return
	}
	acc.rollup.hasBounds = true
	acc.rollup.minLatitudeDegrees = min(acc.rollup.minLatitudeDegrees, lat)
	acc.rollup.maxLatitudeDegrees = max(acc.rollup.maxLatitudeDegrees, lat)
	acc.rollup.minLongitudeDegrees = min(acc.rollup.minLongitudeDegrees, lon)
	acc.rollup.maxLongitudeDegrees = max(acc.rollup.maxLongitudeDegrees, lon)
}

func (acc *dailyRollupAccumulator) addPlaceMetadata(placeName, locality, country, sourceName string) {
	if p := strings.TrimSpace(placeName); p != "" {
		acc.placeSet[p] = struct{}{}
	}
	if l := strings.TrimSpace(locality); l != "" {
		acc.localitySet[l] = struct{}{}
	}
	if c := strings.TrimSpace(country); c != "" {
		acc.countrySet[c] = struct{}{}
	}
	if s := strings.TrimSpace(sourceName); s != "" {
		acc.sourceSet[s] = struct{}{}
	}
}

func (acc *dailyRollupAccumulator) addPoint(pt storedLocationPoint) {
	if acc.rollup.firstPointUnix == 0 {
		acc.rollup.firstPointUnix = pt.recordedUnix
	}
	acc.rollup.lastPointUnix = pt.recordedUnix
	acc.modeSet[pt.captureMode] = struct{}{}
	acc.addPlaceMetadata(pt.placeName, pt.locality, pt.country, pt.sourceName)
	if !pt.horizontalAccuracyMeters.Valid || pt.horizontalAccuracyMeters.Float64 >= 0 {
		acc.addCoordinate(pt.latitudeDegrees, pt.longitudeDegrees)
	}
	if !acc.rollup.accepts(pt, defaultLocationTrackAccuracy) {
		return
	}
	if acc.pendingPoint.recordedUnix == pt.recordedUnix {
		acc.rollup.collapsedDuplicateTimestampCount++
		if trackPointShouldReplace(acc.pendingPoint, pt) {
			acc.pendingPoint = pt
		}
		return
	}
	acc.commitPendingSecondPoint()
	acc.pendingPoint = pt
}

func (acc *dailyRollupAccumulator) commitPendingSecondPoint() {
	if acc.pendingPoint.recordedUnix == 0 {
		return
	}
	acc.rollup.filteredPointCount++
	newSegment := acc.segments.startsNewSegment(acc.pendingPoint)
	if acc.previousPoint.recordedUnix != 0 {
		acc.rollup.addInterval(acc.previousPoint, acc.pendingPoint, newSegment)
	}
	acc.previousPoint = acc.pendingPoint
}

func (acc *dailyRollupAccumulator) addVisit(visit storedLocationVisit) {
	acc.rollup.visits = append(acc.rollup.visits, visit)
	acc.addCoordinate(visit.latitudeDegrees, visit.longitudeDegrees)
	acc.addPlaceMetadata(visit.placeName, visit.locality, visit.country, visit.sourceName)
}

func (acc *dailyRollupAccumulator) finalize() locationDailyRollup {
	acc.commitPendingSecondPoint()
	r := acc.rollup
	r.captureModes = sortedLocationCaptureModes(acc.modeSet)
	r.sources = sortedStringKeys(acc.sourceSet)
	r.places = sortedStringKeys(acc.placeSet)
	r.localities = sortedStringKeys(acc.localitySet)
	r.countries = sortedStringKeys(acc.countrySet)
	return r
}

func sortedLocationCaptureModes(modeSet map[locationCaptureModeKey]struct{}) []locationCaptureModeKey {
	var modes []locationCaptureModeKey
	for mode := range modeSet {
		modes = append(modes, mode)
	}
	sort.Slice(modes, func(i, j int) bool {
		pi := locationCaptureModeTrackPriority(modes[i])
		pj := locationCaptureModeTrackPriority(modes[j])
		if pi != pj {
			return pi > pj
		}
		return modes[i] < modes[j]
	})
	return modes
}

func sortedStringKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for item := range set {
		out = append(out, item)
	}
	sort.Strings(out)
	return out
}

func selectNewestLocationCalendarDates(
	ctx context.Context,
	db locationSQLQueryRunner,
	afterDate string,
	beforeDate string,
	limit int,
) ([]string, error) {
	dateSet := make(map[string]struct{}, limit)
	for _, table := range []string{"location_points", "location_visits"} {
		where := []string{"calendar_date != ''"}
		var args []any
		if afterDate != "" {
			where = append(where, "calendar_date >= ?")
			args = append(args, afterDate)
		}
		if beforeDate != "" {
			where = append(where, "calendar_date <= ?")
			args = append(args, beforeDate)
		}
		args = append(args, limit)
		query := "SELECT calendar_date FROM " + table +
			" WHERE " + strings.Join(where, " AND ") +
			" GROUP BY calendar_date ORDER BY calendar_date DESC LIMIT ?"
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var calDate string
			if err := rows.Scan(&calDate); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if calDate != "" {
				dateSet[calDate] = struct{}{}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	if len(dateSet) == 0 {
		return nil, nil
	}
	dates := make([]string, 0, len(dateSet))
	for calDate := range dateSet {
		dates = append(dates, calDate)
	}
	sort.Slice(dates, func(i, j int) bool {
		return dates[i] > dates[j]
	})
	if len(dates) > limit {
		dates = dates[:limit]
	}
	return dates, nil
}

// buildLocationDailyRollups aggregates archived points and visits into one
// rollup per calendar day, sorted newest day first. Points are streamed one
// calendar day at a time in index order so memory stays bounded regardless of
// archive size. When limit > 0, only the newest limit calendar days in
// [afterDate, beforeDate] are scanned.
func buildLocationDailyRollups(
	ctx context.Context,
	db locationSQLQueryRunner,
	afterDate string,
	beforeDate string,
	limit int,
) ([]locationDailyRollup, error) {
	effectiveAfterDate := afterDate
	effectiveBeforeDate := beforeDate
	if limit > 0 && (afterDate == "" || afterDate != beforeDate) {
		dates, err := selectNewestLocationCalendarDates(ctx, db, afterDate, beforeDate, limit)
		if err != nil {
			return nil, err
		}
		if len(dates) == 0 {
			return nil, nil
		}
		effectiveBeforeDate = dates[0]
		effectiveAfterDate = dates[len(dates)-1]
	}

	dateFilters := []string{"calendar_date != ''"}
	var dateArgs []any
	if effectiveAfterDate != "" {
		dateFilters = append(dateFilters, "calendar_date >= ?")
		dateArgs = append(dateArgs, effectiveAfterDate)
	}
	if effectiveBeforeDate != "" {
		dateFilters = append(dateFilters, "calendar_date <= ?")
		dateArgs = append(dateArgs, effectiveBeforeDate)
	}
	return readLocationDailyRollups(ctx, db, limit, strings.Join(dateFilters, " AND "), dateArgs...)
}

func readLocationDailyRollups(ctx context.Context, db locationSQLQueryRunner, limit int, dateFilter string, args ...any) ([]locationDailyRollup, error) {
	visits, err := readStoredLocationVisits(ctx, db, "WHERE "+dateFilter+" ORDER BY calendar_date DESC, arrival_unix ASC", args...)
	if err != nil {
		return nil, err
	}
	visitsByDate := make(map[string][]storedLocationVisit)
	for _, visit := range visits {
		if visit.calendarDate == "" {
			continue
		}
		visitsByDate[visit.calendarDate] = append(visitsByDate[visit.calendarDate], visit)
	}

	pointQuery := `
		SELECT calendar_date, recorded_unix, recorded_nanos, track_segment_identifier,
		       latitude_degrees, longitude_degrees, horizontal_accuracy_meters,
		       capture_mode, source_name, locality, country, place_name
		FROM location_points
		WHERE ` + dateFilter + `
		ORDER BY calendar_date DESC, recorded_unix, recorded_nanos, content_hash`

	rows, err := db.QueryContext(ctx, pointQuery, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var rollups []locationDailyRollup
	var current *dailyRollupAccumulator
	flushCurrent := func() {
		if current == nil {
			return
		}
		if dayVisits, ok := visitsByDate[current.rollup.calendarDate]; ok {
			for _, visit := range dayVisits {
				current.addVisit(visit)
			}
			delete(visitsByDate, current.rollup.calendarDate)
		}
		rollups = append(rollups, current.finalize())
		current = nil
	}

	for rows.Next() {
		var point storedLocationPoint
		if err := rows.Scan(
			&point.calendarDate,
			&point.recordedUnix,
			&point.recordedNanos,
			&point.trackSegmentIdentifier,
			&point.latitudeDegrees,
			&point.longitudeDegrees,
			&point.horizontalAccuracyMeters,
			&point.captureMode,
			&point.sourceName,
			&point.locality,
			&point.country,
			&point.placeName,
		); err != nil {
			return nil, err
		}
		if current != nil && current.rollup.calendarDate != point.calendarDate {
			flushCurrent()
		}
		if current == nil {
			current = newDailyRollupAccumulator(point.calendarDate)
		}
		current.addPoint(point)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	flushCurrent()

	if len(visitsByDate) > 0 {
		for calDate, dayVisits := range visitsByDate {
			acc := newDailyRollupAccumulator(calDate)
			for _, visit := range dayVisits {
				acc.addVisit(visit)
			}
			rollups = append(rollups, acc.finalize())
		}
		sort.Slice(rollups, func(i, j int) bool {
			return rollups[i].calendarDate > rollups[j].calendarDate
		})
	}
	if limit > 0 && len(rollups) > limit {
		rollups = rollups[:limit]
	}
	return rollups, nil
}

type changedLocationDates map[string]struct{}

// A visit can acquire its arrival time after its departure was archived.
// Refresh both dates, including a deletion if the old date is now empty.
func refreshLocationDailySearchIndex(ctx context.Context, tx *sql.Tx, changedDates changedLocationDates) error {
	for _, date := range sortedStringKeys(changedDates) {
		days, err := readLocationDailyRollups(ctx, tx, 1, "calendar_date = ?", date)
		if err != nil {
			return err
		}
		ref := locationDayReference(date)
		if err := trawlkit.RecordArchiveIndexChange(ctx, tx, trawlkit.NewCanonicalArchiveRecordReference(ref), len(days) == 0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM location_search WHERE reference = ?", ref); err != nil {
			return err
		}
		if len(days) == 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM location_day_counts WHERE calendar_date = ?", date); err != nil {
				return err
			}
			continue
		}
		day := days[0]
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO location_day_counts(calendar_date, point_count, visit_count) VALUES(?,?,?)", date, day.rawPointCount, len(day.visits)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO location_search(reference, body) VALUES(?,?)", ref, locationDaySearchableText(day)); err != nil {
			return err
		}
	}
	return nil
}
