package location

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/control"
	"github.com/opentrawl/opentrawl/trawlkit/flags"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/trawlkit/store"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type App struct{}

var (
	_ trawlkit.CanonicalRecordOpener      = (*App)(nil)
	_ trawlkit.ArchiveIndexChangeExporter = (*App)(nil)
	_ trawlkit.Searcher                   = (*App)(nil)
	_ trawlkit.Updater                    = (*App)(nil)
	_ trawlkit.PluginCapabilityDeclarator = (*App)(nil)
)

func New() *App                                                                   { return &App{} }
func (*App) LoadTrawlerConfiguration(trawlkit.TrawlerConfigurationFilePath) error { return nil }

func (*App) DeclaredPluginCapabilities() *plugincontract.PluginDeclaredCapabilities {
	return &plugincontract.PluginDeclaredCapabilities{
		SupportsArchiveIndexChangeExport: true,
	}
}

func (*App) RegisteredTrawlerDeclaration() trawlkit.RegisteredTrawlerDeclaration {
	return trawlkit.RegisteredTrawlerDeclaration{
		RegisteredTrawler:            trawlkit.NewRegisteredTrawlerIdentity("location"),
		RegisteredTrawlerCommandName: "location",
		RegisteredTrawlerDisplayName: "Location",
		RegisteredTrawlerBranding: &federation.TrawlerBranding{
			SymbolName:  "location.fill",
			AccentColor: "#34C759",
		},
		SourceFreshnessDependency: federation.SourceFreshnessDependency_SOURCE_FRESHNESS_DEPENDENCY_NONE,
		RegisteredTrawlerPrivacyBoundary: control.Privacy{
			Reads:           "Location batches placed in imports/ and Dawarich or GPX files passed to import-dawarich or import-gpx.",
			LeavesMachine:   "Nothing.",
			NetworkRequests: "None.",
		},
	}
}

func (a *App) TrawlerCommands() []trawlkit.TrawlerCommand {
	var commands []trawlkit.TrawlerCommand
	for _, operation := range []federation.SharedTrawlerOperation{
		federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_STATUS,
		federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_UPDATE,
		federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_SEARCH,
		federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN,
	} {
		commands = append(commands, trawlkit.TrawlerCommand{
			SharedTrawlerOperation:           operation,
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandRoutedOnlyByRootSharedCommand,
		})
	}

	var (
		trackAfter       string
		trackBefore      string
		trackFormat      string
		trackMaxAccuracy float64
		trackMode        string
		trackOutput      string

		visitsAfter  string
		visitsBefore string
		visitsLimit  int

		daysAfter  string
		daysBefore string
		daysLimit  int

		compareAfter       string
		compareBefore      string
		compareMaxAccuracy float64
		compareDawarichCSV string
	)

	commands = append(commands,
		trawlkit.TrawlerCommand{
			TrawlerCommandName:                    "import-dawarich",
			TrawlerCommandHelpDescription:         "Import Dawarich GeoJSON, JSON, NDJSON, or CSV location exports",
			TrawlerCommandDiscoveryPlacement:      trawlkit.TrawlerCommandShownOnlyInTrawlerNamespaceHelp,
			TrawlerCommandPositionalArgumentNames: []string{"PATH"},
			TrawlerCommandChangesArchive:          true,
			TrawlerCommandArchiveAccess:           trawlkit.TrawlerCommandArchiveAccessRequired,
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				if len(req.TrawlerCommandPositionalArguments) == 0 {
					return nil, errors.New("path to a Dawarich GeoJSON, JSON, NDJSON, or CSV export is required")
				}
				db := req.OpenedTrawlerArchiveStore.DB()
				if err := ensureLocationArchiveSchema(ctx, db); err != nil {
					return nil, err
				}
				progressFn := func(phase string, done int64, message string) {
					if req.ReportTrawlerCommandProgress != nil {
						req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: phase, Done: done, Message: message})
					}
				}
				var totalStats locationImportStatistics
				for _, pathArg := range req.TrawlerCommandPositionalArguments {
					stats, err := importDawarichPath(ctx, db, pathArg, progressFn)
					if err != nil {
						return nil, err
					}
					totalStats.merge(stats)
				}
				if err := refreshLocationDailySearchIndex(ctx, db); err != nil {
					return nil, err
				}
				if err := recordLocationUpdateCompletion(ctx, db); err != nil {
					return nil, err
				}
				return buildLocationImportReportPresentation("Dawarich", strings.Join(req.TrawlerCommandPositionalArguments, ", "), totalStats), nil
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:                    "import-gpx",
			TrawlerCommandHelpDescription:         "Import GPX track files or a directory of GPX files",
			TrawlerCommandDiscoveryPlacement:      trawlkit.TrawlerCommandShownOnlyInTrawlerNamespaceHelp,
			TrawlerCommandPositionalArgumentNames: []string{"PATH"},
			TrawlerCommandChangesArchive:          true,
			TrawlerCommandArchiveAccess:           trawlkit.TrawlerCommandArchiveAccessRequired,
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				if len(req.TrawlerCommandPositionalArguments) == 0 {
					return nil, errors.New("path to a .gpx file or directory is required")
				}
				db := req.OpenedTrawlerArchiveStore.DB()
				if err := ensureLocationArchiveSchema(ctx, db); err != nil {
					return nil, err
				}
				progressFn := func(phase string, done int64, message string) {
					if req.ReportTrawlerCommandProgress != nil {
						req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: phase, Done: done, Message: message})
					}
				}
				var totalStats locationImportStatistics
				for _, pathArg := range req.TrawlerCommandPositionalArguments {
					stats, err := importGPXPath(ctx, db, pathArg, progressFn)
					if err != nil {
						return nil, err
					}
					totalStats.merge(stats)
				}
				if err := refreshLocationDailySearchIndex(ctx, db); err != nil {
					return nil, err
				}
				if err := recordLocationUpdateCompletion(ctx, db); err != nil {
					return nil, err
				}
				return buildLocationImportReportPresentation("GPX", strings.Join(req.TrawlerCommandPositionalArguments, ", "), totalStats), nil
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:               "track",
			TrawlerCommandHelpDescription:    "Export an accuracy-filtered, chronologically ordered track for a time window",
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(fs *flag.FlagSet) {
				fs.StringVar(&trackAfter, "after", "", "Start time (ISO-8601 timestamp or YYYY-MM-DD)")
				fs.StringVar(&trackBefore, "before", "", "End time (ISO-8601 timestamp or YYYY-MM-DD)")
				fs.StringVar(&trackFormat, "format", string(locationTrackExportFormatGPX), "Export format: gpx, geojson, or tsv")
				fs.Float64Var(&trackMaxAccuracy, "max-accuracy", defaultTrackMaxAccuracyMeters, "Maximum horizontal accuracy in meters (0 disables filter)")
				fs.StringVar(&trackMode, "mode", "", "Filter by capture mode: passive, filming_walk, dawarich, or gpx")
				fs.StringVar(&trackOutput, "output", "", "Write exported track to PATH instead of displaying inline")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runLocationTrackCommand(ctx, req, trackAfter, trackBefore, trackFormat, trackMaxAccuracy, trackMode, trackOutput)
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:               "visits",
			TrawlerCommandHelpDescription:    "List place visits, newest first",
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(fs *flag.FlagSet) {
				fs.StringVar(&visitsAfter, "after", "", "First date, YYYY-MM-DD")
				fs.StringVar(&visitsBefore, "before", "", "Last date, YYYY-MM-DD")
				fs.IntVar(&visitsLimit, "limit", 30, "Maximum visits")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runLocationVisitsCommand(ctx, req, visitsAfter, visitsBefore, visitsLimit)
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:               "days",
			TrawlerCommandHelpDescription:    "List daily location summaries, newest first",
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(fs *flag.FlagSet) {
				fs.StringVar(&daysAfter, "after", "", "First date, YYYY-MM-DD")
				fs.StringVar(&daysBefore, "before", "", "Last date, YYYY-MM-DD")
				fs.IntVar(&daysLimit, "limit", 30, "Maximum days")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runLocationDaysCommand(ctx, req, daysAfter, daysBefore, daysLimit)
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:               "compare",
			TrawlerCommandHelpDescription:    "Compare OpenTrawl passive location tracking against Dawarich over an overlapping time window",
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownOnlyInTrawlerNamespaceHelp,
			TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(fs *flag.FlagSet) {
				fs.StringVar(&compareAfter, "after", "", "Start time (RFC3339 or YYYY-MM-DD)")
				fs.StringVar(&compareBefore, "before", "", "End time (RFC3339 or YYYY-MM-DD)")
				fs.Float64Var(&compareMaxAccuracy, "max-accuracy", defaultTrackMaxAccuracyMeters, "Maximum horizontal accuracy in meters (0 disables filter)")
				fs.StringVar(&compareDawarichCSV, "dawarich-csv", "", "Optional path to a fresh Dawarich CSV export to compare without importing")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runLocationCompareCommand(ctx, req, compareAfter, compareBefore, compareMaxAccuracy, compareDawarichCSV)
			},
		},
	)
	return commands
}

func validateOptionalLocationCalendarDateFlag(optionName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if !locationCalendarDatePattern.MatchString(trimmed) {
		return "", render.DateOptionNeedsTime(optionName)
	}
	if _, err := time.Parse("2006-01-02", trimmed); err != nil {
		return "", render.DateOptionNeedsTime(optionName)
	}
	return trimmed, nil
}

func runLocationTrackCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	afterRaw string,
	beforeRaw string,
	formatRaw string,
	maxAccuracyMeters float64,
	modeRaw string,
	outputPath string,
) (*command.TrawlerCommandResponse, error) {
	if strings.TrimSpace(afterRaw) == "" && strings.TrimSpace(beforeRaw) == "" {
		return nil, errors.New("specify at least --after or --before (ISO-8601 timestamp or YYYY-MM-DD)")
	}
	var afterUTC, beforeUTC time.Time
	if strings.TrimSpace(afterRaw) != "" {
		parsed, err := flags.Date(afterRaw)
		if err != nil {
			return nil, render.DateOptionNeedsTime("--after")
		}
		afterUTC = parsed
	}
	if strings.TrimSpace(beforeRaw) != "" {
		parsed, err := flags.ParseDateOrTimeThroughEndOfEnteredPrecision(beforeRaw)
		if err != nil {
			return nil, render.DateOptionNeedsTime("--before")
		}
		beforeUTC = parsed
	}
	if !afterUTC.IsZero() && !beforeUTC.IsZero() && beforeUTC.Before(afterUTC) {
		return nil, errors.New("--before must not be earlier than --after")
	}
	if !isFiniteFloat64(maxAccuracyMeters) || maxAccuracyMeters < 0 {
		return nil, errors.New("--max-accuracy must be zero or positive")
	}
	format, err := parseLocationTrackExportFormat(formatRaw)
	if err != nil {
		return nil, err
	}
	modeFilter, err := parseLocationCaptureModeFilter(modeRaw)
	if err != nil {
		return nil, err
	}

	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	res, err := buildLocationTrackExport(ctx, db, locationTrackExportOptions{
		afterUTC:          afterUTC,
		beforeUTC:         beforeUTC,
		format:            format,
		maxAccuracyMeters: maxAccuracyMeters,
		captureModeFilter: modeFilter,
		outputFilePath:    outputPath,
	})
	if err != nil {
		return nil, err
	}
	return buildLocationTrackExportPresentation(res), nil
}

func runLocationVisitsCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	afterRaw string,
	beforeRaw string,
	limit int,
) (*command.TrawlerCommandResponse, error) {
	if limit < 1 {
		return nil, render.LimitMustBeAtLeastOne()
	}
	afterDate, err := validateOptionalLocationCalendarDateFlag("--after", afterRaw)
	if err != nil {
		return nil, err
	}
	beforeDate, err := validateOptionalLocationCalendarDateFlag("--before", beforeRaw)
	if err != nil {
		return nil, err
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	var where []string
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
	whereSQL := "ORDER BY arrival_unix DESC LIMIT ?"
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ") + " " + whereSQL
	}
	visits, err := readStoredLocationVisits(ctx, db, whereSQL, args...)
	if err != nil {
		return nil, err
	}
	return buildLocationVisitsPresentation(visits), nil
}

func runLocationDaysCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	afterRaw string,
	beforeRaw string,
	limit int,
) (*command.TrawlerCommandResponse, error) {
	if limit < 1 {
		return nil, render.LimitMustBeAtLeastOne()
	}
	afterDate, err := validateOptionalLocationCalendarDateFlag("--after", afterRaw)
	if err != nil {
		return nil, err
	}
	beforeDate, err := validateOptionalLocationCalendarDateFlag("--before", beforeRaw)
	if err != nil {
		return nil, err
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	days, err := buildLocationDailyRollups(ctx, db, afterDate, beforeDate, limit)
	if err != nil {
		return nil, err
	}
	return buildLocationDaysPresentation(days), nil
}

func runLocationCompareCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	afterRaw string,
	beforeRaw string,
	maxAccuracyMeters float64,
	dawarichCSVFilePath string,
) (*command.TrawlerCommandResponse, error) {
	var afterUTC, beforeUTC time.Time
	if strings.TrimSpace(afterRaw) != "" {
		parsed, err := flags.Date(afterRaw)
		if err != nil {
			return nil, render.DateOptionNeedsTime("--after")
		}
		afterUTC = parsed
	}
	if strings.TrimSpace(beforeRaw) != "" {
		parsed, err := flags.ParseDateOrTimeThroughEndOfEnteredPrecision(beforeRaw)
		if err != nil {
			return nil, render.DateOptionNeedsTime("--before")
		}
		beforeUTC = parsed
	}
	if !afterUTC.IsZero() && !beforeUTC.IsZero() && beforeUTC.Before(afterUTC) {
		return nil, errors.New("--before must not be earlier than --after")
	}
	if !isFiniteFloat64(maxAccuracyMeters) || maxAccuracyMeters < 0 {
		return nil, errors.New("--max-accuracy must be zero or positive")
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	report, err := buildLocationSourceComparison(ctx, db, locationSourceComparisonOptions{
		afterUTC:            afterUTC,
		beforeUTC:           beforeUTC,
		maxAccuracyMeters:   maxAccuracyMeters,
		dawarichCSVFilePath: dawarichCSVFilePath,
	})
	if err != nil {
		return nil, err
	}
	return buildLocationSourceComparisonPresentation(report), nil
}

func (*App) Status(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*status.TrawlerStatusResponse, error) {
	response := &status.TrawlerStatusResponse{TrawlerArchiveStatus: &status.TrawlerArchiveStatus{}}
	if req.OpenedTrawlerArchiveStore == nil {
		return response, nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}

	var pointCount, visitCount, distinctDays uint64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM location_points").Scan(&pointCount); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM location_visits").Scan(&visitCount); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, `
		SELECT count(*) FROM (
			SELECT calendar_date FROM location_points WHERE calendar_date != ''
			UNION
			SELECT calendar_date FROM location_visits WHERE calendar_date != ''
		)`).Scan(&distinctDays); err != nil {
		return nil, err
	}

	response.TrawlerArchiveStatus.ArchiveContentCountsAfterLastSuccessfullyCompletedUpdate = []*status.ArchiveContentCountAfterLastSuccessfullyCompletedUpdate{
		{
			ArchiveContentKindName:        "points",
			ArchiveContentKindDisplayName: "points",
			ArchiveContentCount:           pointCount,
		},
		{
			ArchiveContentKindName:        "visits",
			ArchiveContentKindDisplayName: "visits",
			ArchiveContentCount:           visitCount,
		},
		{
			ArchiveContentKindName:        "days",
			ArchiveContentKindDisplayName: "days",
			ArchiveContentCount:           distinctDays,
		},
	}

	var completedText string
	if err := db.QueryRowContext(ctx, "SELECT completed_time FROM location_update_completion WHERE singleton=1").Scan(&completedText); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if completedText != "" {
		completed := &timestamppb.Timestamp{}
		if err := prototext.Unmarshal([]byte(completedText), completed); err != nil {
			return nil, err
		}
		response.TrawlerArchiveStatus.LastSuccessfullyCompletedArchiveUpdateTime = completed
	}

	var newestPointUnix, newestVisitUnix sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT max(recorded_unix) FROM location_points").Scan(&newestPointUnix); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, "SELECT max(arrival_unix) FROM location_visits").Scan(&newestVisitUnix); err != nil {
		return nil, err
	}
	newest := int64(0)
	if newestPointUnix.Valid && newestPointUnix.Int64 > newest {
		newest = newestPointUnix.Int64
	}
	if newestVisitUnix.Valid && newestVisitUnix.Int64 > newest {
		newest = newestVisitUnix.Int64
	}
	if newest > 0 {
		response.TrawlerArchiveStatus.NewestArchivedRecordTime = timestamppb.New(time.Unix(newest, 0))
	}
	response.TrawlerArchiveStatus.TrawlerArchiveCanAnswerCurrentCommands = true
	return response, nil
}

func (*App) OpenCanonicalRecord(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	canonicalReference *trawlkit.CanonicalArchiveRecordReference,
) (*open.OpenRecord, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	ref := trawlkit.CanonicalArchiveRecordReferenceText(canonicalReference)

	wrapOpened := func(pres *open.TrawlerSpecificOpenedRecordPresentation) *open.OpenRecord {
		return &open.OpenRecord{
			RecordTrawler:            trawlkit.NewRegisteredTrawlerIdentity("location"),
			CanonicalRecordReference: canonicalReference,
			TypedOpenedRecord: &open.OpenRecord_TrawlerSpecificOpenedRecordPresentation{
				TrawlerSpecificOpenedRecordPresentation: pres,
			},
		}
	}

	if dayDate, ok := strings.CutPrefix(ref, locationReferencePrefixDay); ok && locationCalendarDatePattern.MatchString(dayDate) {
		days, err := buildLocationDailyRollups(ctx, db, dayDate, dayDate, 1)
		if err != nil {
			return nil, err
		}
		if len(days) == 0 {
			return nil, fmt.Errorf("location day %s not found", dayDate)
		}
		return wrapOpened(buildOpenedLocationDayPresentation(days[0])), nil
	}

	if visitKey, ok := strings.CutPrefix(ref, locationReferencePrefixVisit); ok && strings.TrimSpace(visitKey) != "" {
		visits, err := readStoredLocationVisits(ctx, db, "WHERE visit_key=?", strings.ToLower(strings.TrimSpace(visitKey)))
		if err != nil {
			return nil, err
		}
		if len(visits) == 0 {
			return nil, fmt.Errorf("location visit %s not found", visitKey)
		}
		return wrapOpened(buildOpenedLocationVisitPresentation(visits[0])), nil
	}

	return nil, fmt.Errorf("location record %q not found", ref)
}

type locationRankedSearchMatch struct {
	sortUnix int64
	match    *search.TrawlerSearchMatch
}

// Search is the per-trawler fallback search used when core index.db is
// unavailable. Normal searches read index.db (populated by ExportArchiveIndexChanges).
func (*App) Search(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, query trawlkit.Query) (*search.TrawlerSearchResponse, error) {
	response := &search.TrawlerSearchResponse{}
	if strings.TrimSpace(query.Text) == "" || query.PersonFilter.ResolvedPersonFilter() != nil || query.PersonFilter.UnresolvedPersonFilterText() != "" {
		return response, nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureLocationArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		"SELECT reference, "+store.FTS5MarkedSearchResultSnippetSQLExpression("location_search", 1)+" FROM location_search WHERE location_search MATCH ?",
		store.FTS5TokenQuery(query.Text))
	if err != nil {
		return nil, err
	}
	snippets := map[string]string{}
	for rows.Next() {
		var reference, snippet string
		if err := rows.Scan(&reference, &snippet); err != nil {
			_ = rows.Close()
			return nil, err
		}
		snippets[reference] = snippet
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	var ranked []locationRankedSearchMatch
	for reference, snippet := range snippets {
		switch {
		case strings.HasPrefix(reference, locationReferencePrefixDay):
			dayDate := strings.TrimPrefix(reference, locationReferencePrefixDay)
			days, dayErr := buildLocationDailyRollups(ctx, db, dayDate, dayDate, 1)
			if dayErr != nil || len(days) == 0 {
				continue
			}
			day := days[0]
			parsedDay, parseErr := time.ParseInLocation("2006-01-02", day.calendarDate, time.Local)
			if parseErr != nil {
				continue
			}
			dayStartUnix := parsedDay.Unix()
			dayEndUnix := parsedDay.AddDate(0, 0, 1).Unix() - 1
			if (!query.After.IsZero() && dayEndUnix < query.After.Unix()) || (!query.Before.IsZero() && dayStartUnix > query.Before.Unix()) {
				continue
			}
			ranked = append(ranked, locationRankedSearchMatch{
				sortUnix: dayStartUnix,
				match: &search.TrawlerSearchMatch{
					RecordAnchor:             trawlkit.NewRecordAnchorIdentifier(locationDetailAnchorIdentifier),
					CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(reference),
					SearchMatchPresentation: &search.SearchMatchPresentation{
						MatchingRecordKindDisplayName:       "Location",
						MatchingRecordDisplayName:           locationDayTitle(day),
						MatchingRecordAssociatedTime:        locationAssociatedTime(dayStartUnix, true, day.calendarDate),
						SearchMatchTextFieldsInDisplayOrder: []*search.SearchMatchTextField{trawlkit.NewSearchMatchTextFieldFromFTS5TextRuns("Location", store.ParseFTS5MarkedText(snippet))},
					},
				},
			})

		case strings.HasPrefix(reference, locationReferencePrefixVisit):
			visitKey := strings.TrimPrefix(reference, locationReferencePrefixVisit)
			visits, vErr := readStoredLocationVisits(ctx, db, "WHERE visit_key=?", visitKey)
			if vErr != nil || len(visits) == 0 {
				continue
			}
			visit := visits[0]
			if (!query.After.IsZero() && visit.arrivalUnix < query.After.Unix()) || (!query.Before.IsZero() && visit.arrivalUnix > query.Before.Unix()) {
				continue
			}
			ranked = append(ranked, locationRankedSearchMatch{
				sortUnix: visit.arrivalUnix,
				match: &search.TrawlerSearchMatch{
					RecordAnchor:             trawlkit.NewRecordAnchorIdentifier(locationDetailAnchorIdentifier),
					CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(reference),
					SearchMatchPresentation: &search.SearchMatchPresentation{
						MatchingRecordKindDisplayName:       "Location",
						MatchingRecordDisplayName:           locationVisitTitle(visit),
						MatchingRecordAssociatedTime:        locationAssociatedTime(visit.arrivalUnix, false, ""),
						SearchMatchTextFieldsInDisplayOrder: []*search.SearchMatchTextField{trawlkit.NewSearchMatchTextFieldFromFTS5TextRuns("Location", store.ParseFTS5MarkedText(snippet))},
					},
				},
			})
		}
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].sortUnix > ranked[j].sortUnix
	})
	response.TotalSearchMatches = uint64(len(ranked))
	if query.Limit > 0 && len(ranked) > query.Limit {
		ranked = ranked[:query.Limit]
		response.MoreSearchMatchesExist = true
	}
	response.TrawlerSearchMatchesInDisplayOrder = make([]*search.TrawlerSearchMatch, 0, len(ranked))
	for _, item := range ranked {
		response.TrawlerSearchMatchesInDisplayOrder = append(response.TrawlerSearchMatchesInDisplayOrder, item.match)
	}
	return response, nil
}

func (*App) RecordSuccessfullyCompletedArchiveUpdate(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) error {
	return recordLocationUpdateCompletion(ctx, req.OpenedTrawlerArchiveStore.DB())
}
