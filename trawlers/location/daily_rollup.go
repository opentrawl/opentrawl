package location

import (
	"context"
	"database/sql"
	"math"
	"sort"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
)

const defaultTrackMaxAccuracyMeters = 65.0

// locationDailyRollup summarizes one calendar day of archived points and
// visits so daily listings, `trawl open location:day/YYYY-MM-DD`, and core
// index.db expose bounded human-readable facts without indexing raw GPS ticks.
type locationDailyRollup struct {
	calendarDate        string
	pointCount          uint64
	filteredPointCount  uint64
	distanceMeters      float64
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

type dailyRollupTrackPoint struct {
	recordedUnix             int64
	latitudeDegrees          float64
	longitudeDegrees         float64
	horizontalAccuracyMeters float64
	captureMode              locationCaptureModeKey
}

type dailyRollupAccumulator struct {
	rollup      locationDailyRollup
	modeSet     map[locationCaptureModeKey]struct{}
	sourceSet   map[string]struct{}
	placeSet    map[string]struct{}
	localitySet map[string]struct{}
	countrySet  map[string]struct{}

	// Streaming single-second deduplication and Haversine accumulation for
	// points arriving ordered by recorded_unix ASC within one calendar day.
	hasPreviousCommittedPoint bool
	previousCommittedLat      float64
	previousCommittedLon      float64
	hasPendingSecondPoint     bool
	pendingSecondPoint        dailyRollupTrackPoint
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
	if lat < acc.rollup.minLatitudeDegrees {
		acc.rollup.minLatitudeDegrees = lat
	}
	if lat > acc.rollup.maxLatitudeDegrees {
		acc.rollup.maxLatitudeDegrees = lat
	}
	if lon < acc.rollup.minLongitudeDegrees {
		acc.rollup.minLongitudeDegrees = lon
	}
	if lon > acc.rollup.maxLongitudeDegrees {
		acc.rollup.maxLongitudeDegrees = lon
	}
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

func (acc *dailyRollupAccumulator) addPoint(
	recordedUnix int64,
	latitudeDegrees float64,
	longitudeDegrees float64,
	horizontalAccuracyMeters float64,
	captureMode locationCaptureModeKey,
	sourceName string,
	locality string,
	country string,
	placeName string,
) {
	acc.rollup.pointCount++
	if acc.rollup.firstPointUnix == 0 || recordedUnix < acc.rollup.firstPointUnix {
		acc.rollup.firstPointUnix = recordedUnix
	}
	if recordedUnix > acc.rollup.lastPointUnix {
		acc.rollup.lastPointUnix = recordedUnix
	}
	acc.modeSet[captureMode] = struct{}{}
	acc.addPlaceMetadata(placeName, locality, country, sourceName)
	if horizontalAccuracyMeters <= defaultTrackMaxAccuracyMeters {
		acc.addCoordinate(latitudeDegrees, longitudeDegrees)
		acc.addFilteredTrackPoint(dailyRollupTrackPoint{
			recordedUnix:             recordedUnix,
			latitudeDegrees:          latitudeDegrees,
			longitudeDegrees:         longitudeDegrees,
			horizontalAccuracyMeters: horizontalAccuracyMeters,
			captureMode:              captureMode,
		})
	} else if !acc.rollup.hasBounds {
		acc.addCoordinate(latitudeDegrees, longitudeDegrees)
	}
}

func (acc *dailyRollupAccumulator) addFilteredTrackPoint(candidate dailyRollupTrackPoint) {
	if !acc.hasPendingSecondPoint {
		acc.pendingSecondPoint = candidate
		acc.hasPendingSecondPoint = true
		return
	}
	if acc.pendingSecondPoint.recordedUnix == candidate.recordedUnix {
		if trackPointFixShouldReplace(
			acc.pendingSecondPoint.horizontalAccuracyMeters,
			acc.pendingSecondPoint.captureMode,
			candidate.horizontalAccuracyMeters,
			candidate.captureMode,
		) {
			acc.pendingSecondPoint = candidate
		}
		return
	}
	acc.commitPendingSecondPoint()
	acc.pendingSecondPoint = candidate
	acc.hasPendingSecondPoint = true
}

func (acc *dailyRollupAccumulator) commitPendingSecondPoint() {
	if !acc.hasPendingSecondPoint {
		return
	}
	acc.rollup.filteredPointCount++
	if acc.hasPreviousCommittedPoint {
		acc.rollup.distanceMeters += haversineDistanceMeters(
			acc.previousCommittedLat,
			acc.previousCommittedLon,
			acc.pendingSecondPoint.latitudeDegrees,
			acc.pendingSecondPoint.longitudeDegrees,
		)
	}
	acc.previousCommittedLat = acc.pendingSecondPoint.latitudeDegrees
	acc.previousCommittedLon = acc.pendingSecondPoint.longitudeDegrees
	acc.hasPreviousCommittedPoint = true
	acc.hasPendingSecondPoint = false
}

func (acc *dailyRollupAccumulator) addVisit(visit storedLocationVisit) {
	acc.rollup.visits = append(acc.rollup.visits, visit)
	acc.addCoordinate(visit.latitudeDegrees, visit.longitudeDegrees)
	acc.addPlaceMetadata(visit.placeName, visit.locality, visit.country, visit.sourceName)
}

func (acc *dailyRollupAccumulator) finalize() locationDailyRollup {
	acc.commitPendingSecondPoint()
	r := acc.rollup
	for mode := range acc.modeSet {
		r.captureModes = append(r.captureModes, mode)
	}
	sort.Slice(r.captureModes, func(i, j int) bool {
		pi := locationCaptureModeTrackPriority(r.captureModes[i])
		pj := locationCaptureModeTrackPriority(r.captureModes[j])
		if pi != pj {
			return pi > pj
		}
		return r.captureModes[i] < r.captureModes[j]
	})
	r.sources = sortedStringKeys(acc.sourceSet)
	r.places = sortedStringKeys(acc.placeSet)
	r.localities = sortedStringKeys(acc.localitySet)
	r.countries = sortedStringKeys(acc.countrySet)
	return r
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

	// Matches idx_location_points_calendar_date(calendar_date DESC, recorded_unix ASC)
	// so SQLite streams each calendar day chronologically without a temp B-tree.
	pointQuery := `
		SELECT calendar_date, recorded_unix,
		       latitude_degrees, longitude_degrees, horizontal_accuracy_meters,
		       capture_mode, source_name, locality, country, place_name
		FROM location_points
		WHERE ` + dateFilter + `
		ORDER BY calendar_date DESC, recorded_unix ASC`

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
		var (
			calendarDate             string
			recordedUnix             int64
			latitudeDegrees          float64
			longitudeDegrees         float64
			horizontalAccuracyMeters float64
			mode                     string
			sourceName               string
			locality                 string
			country                  string
			placeName                string
		)
		if err := rows.Scan(
			&calendarDate,
			&recordedUnix,
			&latitudeDegrees,
			&longitudeDegrees,
			&horizontalAccuracyMeters,
			&mode,
			&sourceName,
			&locality,
			&country,
			&placeName,
		); err != nil {
			return nil, err
		}
		if calendarDate == "" {
			continue
		}
		if current != nil && current.rollup.calendarDate != calendarDate {
			flushCurrent()
		}
		if current == nil {
			current = newDailyRollupAccumulator(calendarDate)
		}
		current.addPoint(
			recordedUnix,
			latitudeDegrees,
			longitudeDegrees,
			horizontalAccuracyMeters,
			locationCaptureModeKey(mode),
			sourceName,
			locality,
			country,
			placeName,
		)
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
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO location_day_counts(calendar_date, point_count, visit_count) VALUES(?,?,?)", date, day.pointCount, len(day.visits)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO location_search(reference, body) VALUES(?,?)", ref, locationDaySearchableText(day)); err != nil {
			return err
		}
	}
	return nil
}
