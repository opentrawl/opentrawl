package reminders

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
	"github.com/opentrawl/opentrawl/trawlkit/openrecord"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"github.com/opentrawl/opentrawl/trawlkit/store"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	remindersTrawlerIdentity = "reminders"
	defaultRemindersLimit    = 30
)

type App struct{}

var (
	_ trawlkit.Trawler                                     = (*App)(nil)
	_ trawlkit.Updater                                     = (*App)(nil)
	_ trawlkit.Searcher                                    = (*App)(nil)
	_ trawlkit.CanonicalRecordOpener                       = (*App)(nil)
	_ trawlkit.ArchiveIndexChangeExporter                  = (*App)(nil)
	_ trawlkit.PluginCapabilityDeclarator                  = (*App)(nil)
	_ trawlkit.SuccessfullyCompletedArchiveUpdateRecorder  = (*App)(nil)
)

func New() *App                                                                   { return &App{} }
func (*App) LoadTrawlerConfiguration(trawlkit.TrawlerConfigurationFilePath) error { return nil }

func (*App) DeclaredPluginCapabilities() *plugincontract.PluginDeclaredCapabilities {
	return &plugincontract.PluginDeclaredCapabilities{
		DeclaredReadPaths:                []string{"~/Library/Group Containers/group.com.apple.reminders"},
		SupportsArchiveIndexChangeExport: true,
	}
}

func (*App) RegisteredTrawlerDeclaration() trawlkit.RegisteredTrawlerDeclaration {
	return trawlkit.RegisteredTrawlerDeclaration{
		RegisteredTrawler:            trawlkit.NewRegisteredTrawlerIdentity(remindersTrawlerIdentity),
		RegisteredTrawlerCommandName: "reminders",
		RegisteredTrawlerDisplayName: "Reminders",
		RegisteredTrawlerBranding: &federation.TrawlerBranding{
			SymbolName:              "checklist",
			AccentColor:             "#FF9500",
			BundleIdentifier:        "com.apple.reminders",
			ArtworkBundleIdentifier: "com.apple.reminders",
		},
		SourceFreshnessDependency: federation.SourceFreshnessDependency_SOURCE_FRESHNESS_DEPENDENCY_NONE,
		RegisteredTrawlerPrivacyBoundary: control.Privacy{
			Reads:           "Local Apple Reminders SQLite stores and EventKit export batches staged in imports/.",
			LeavesMachine:   "Nothing. Updates and searches stay on your Mac.",
			NetworkRequests: "None. Updates use only local data and staged imports.",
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
		listCompleted bool
		listAll       bool
		listName      string
		listLimit     int
	)

	commands = append(commands,
		trawlkit.TrawlerCommand{
			TrawlerCommandName:               "list",
			TrawlerCommandHelpDescription:    "List reminders (open by default, or --completed / --all, optionally filtered by --list)",
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(flags *flag.FlagSet) {
				listCompleted = false
				listAll = false
				listName = ""
				listLimit = defaultRemindersLimit
				flags.BoolVar(&listCompleted, "completed", false, "Show only completed reminders")
				flags.BoolVar(&listAll, "all", false, "Show both open and completed reminders")
				flags.StringVar(&listName, "list", "", "Filter by reminder list name")
				flags.IntVar(&listLimit, "limit", defaultRemindersLimit, "Maximum reminders to return")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runRemindersListCommand(ctx, req, listCompleted, listAll, listName, listLimit)
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:               "lists",
			TrawlerCommandHelpDescription:    "List reminder lists with open and completed counts",
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessRequired,
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runReminderListsCommand(ctx, req)
			},
		},
	)
	return commands
}

func (*App) Status(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*status.TrawlerStatusResponse, error) {
	response := &status.TrawlerStatusResponse{TrawlerArchiveStatus: &status.TrawlerArchiveStatus{}}
	if req.OpenedTrawlerArchiveStore == nil {
		return response, nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
		return nil, err
	}

	var totalReminders, openReminders, listCount uint64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM reminders_items").Scan(&totalReminders); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM reminders_items WHERE completed=0").Scan(&openReminders); err != nil {
		return nil, err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM reminders_lists").Scan(&listCount); err != nil {
		return nil, err
	}

	response.TrawlerArchiveStatus.ArchiveContentCountsAfterLastSuccessfullyCompletedUpdate = []*status.ArchiveContentCountAfterLastSuccessfullyCompletedUpdate{
		{
			ArchiveContentKindName:        "reminders",
			ArchiveContentKindDisplayName: "reminders",
			ArchiveContentCount:           totalReminders,
		},
		{
			ArchiveContentKindName:        "open_reminders",
			ArchiveContentKindDisplayName: "open",
			ArchiveContentCount:           openReminders,
		},
		{
			ArchiveContentKindName:        "lists",
			ArchiveContentKindDisplayName: "lists",
			ArchiveContentCount:           listCount,
		},
	}

	var completedText string
	if err := db.QueryRowContext(ctx, "SELECT completed_time FROM reminders_update_completion WHERE singleton=1").Scan(&completedText); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if completedText != "" {
		completed := &timestamppb.Timestamp{}
		if err := prototext.Unmarshal([]byte(completedText), completed); err != nil {
			return nil, err
		}
		response.TrawlerArchiveStatus.LastSuccessfullyCompletedArchiveUpdateTime = completed
	}

	var newestUnix sql.NullInt64
	if err := db.QueryRowContext(ctx, `
		SELECT max(max(last_modified_unix, due_unix, completed_unix, created_unix))
		FROM reminders_items`).Scan(&newestUnix); err != nil {
		return nil, err
	}
	if newestUnix.Valid && newestUnix.Int64 > 0 {
		response.TrawlerArchiveStatus.NewestArchivedRecordTime = timestamppb.New(time.Unix(newestUnix.Int64, 0).UTC())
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
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	ref := trawlkit.CanonicalArchiveRecordReferenceText(canonicalReference)

	wrapOpened := func(pres *open.TrawlerSpecificOpenedRecordPresentation) (*open.OpenRecord, error) {
		rec := &open.OpenRecord{
			RecordTrawler:            trawlkit.NewRegisteredTrawlerIdentity(remindersTrawlerIdentity),
			CanonicalRecordReference: canonicalReference,
			TypedOpenedRecord: &open.OpenRecord_TrawlerSpecificOpenedRecordPresentation{
				TrawlerSpecificOpenedRecordPresentation: pres,
			},
		}
		if err := openrecord.Validate(rec); err != nil {
			return nil, err
		}
		return rec, nil
	}

	if idText, ok := strings.CutPrefix(ref, reminderReferencePrefix); ok {
		canonicalID := ReminderCanonicalIdentifier(normalizeReminderLookupIdentifier(idText))
		item, found, err := readStoredReminderItemByCanonicalID(ctx, db, canonicalID)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("reminder not found")
		}
		subtasks, err := readStoredReminderItems(
			ctx,
			db,
			"WHERE parent_canonical_identifier=? ORDER BY completed ASC, CASE WHEN due_unix > 0 THEN 0 ELSE 1 END ASC, due_unix ASC, created_unix ASC",
			string(item.canonicalIdentifier),
		)
		if err != nil {
			return nil, err
		}
		return wrapOpened(buildOpenedReminderItemPresentation(item, subtasks))
	}

	if idText, ok := strings.CutPrefix(ref, reminderListReferencePrefix); ok {
		listCanonicalID := ReminderListCanonicalIdentifier(normalizeReminderLookupIdentifier(idText))
		list, found, err := readStoredReminderListByCanonicalID(ctx, db, listCanonicalID)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("reminder list not found")
		}
		var openCount, completedCount uint64
		if err := db.QueryRowContext(
			ctx,
			"SELECT COALESCE(SUM(CASE WHEN completed=0 THEN 1 ELSE 0 END), 0), COALESCE(SUM(CASE WHEN completed=1 THEN 1 ELSE 0 END), 0) FROM reminders_items WHERE list_canonical_identifier=?",
			string(list.canonicalIdentifier),
		).Scan(&openCount, &completedCount); err != nil {
			return nil, err
		}
		openItems, err := readStoredReminderItems(
			ctx,
			db,
			"WHERE list_canonical_identifier=? AND completed=0 ORDER BY CASE WHEN due_unix > 0 THEN 0 ELSE 1 END ASC, due_unix ASC, last_modified_unix DESC LIMIT ?",
			string(list.canonicalIdentifier),
			maxInlineListPreviewReminders,
		)
		if err != nil {
			return nil, err
		}
		return wrapOpened(buildOpenedReminderListPresentation(list, openCount, completedCount, openItems))
	}

	return nil, fmt.Errorf("unsupported reminders canonical reference %q", ref)
}

// Search is the per-trawler fallback search used when core index.db is
// unavailable. Normal searches read unified index.db populated by
// ExportArchiveIndexChanges.
func (*App) Search(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, query trawlkit.Query) (*search.TrawlerSearchResponse, error) {
	response := &search.TrawlerSearchResponse{}
	if strings.TrimSpace(query.Text) == "" ||
		query.PersonFilter.ResolvedPersonFilter() != nil ||
		query.PersonFilter.UnresolvedPersonFilterText() != "" {
		return response, nil
	}
	matchQuery := store.FTS5TokenQuery(query.Text)
	if matchQuery == "" {
		return response, nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(
		ctx,
		"SELECT reference, "+
			store.FTS5MarkedSearchResultSnippetSQLExpression("reminders_search", 1)+", "+
			store.FTS5MarkedSearchResultSnippetSQLExpression("reminders_search", 2)+
			" FROM reminders_search WHERE reminders_search MATCH ?",
		matchQuery,
	)
	if err != nil {
		return nil, err
	}
	type matchedSnippets struct {
		titleSnippet string
		notesSnippet string
	}
	snippetsByRef := map[string]matchedSnippets{}
	var matchedRefs []string
	for rows.Next() {
		var ref, titleSnippet, notesSnippet string
		if err := rows.Scan(&ref, &titleSnippet, &notesSnippet); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if _, seen := snippetsByRef[ref]; !seen {
			matchedRefs = append(matchedRefs, ref)
		}
		snippetsByRef[ref] = matchedSnippets{titleSnippet: titleSnippet, notesSnippet: notesSnippet}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, ref := range matchedRefs {
		items, err := readStoredReminderItems(ctx, db, "WHERE reference=?", ref)
		if err != nil || len(items) == 0 {
			continue
		}
		item := items[0]
		occurredUnix, hasTimeOfDay := reminderPrimaryAssociatedUnix(item)
		if !query.After.IsZero() && (occurredUnix == 0 || occurredUnix < query.After.Unix()) {
			continue
		}
		if !query.Before.IsZero() && (occurredUnix == 0 || occurredUnix > query.Before.Unix()) {
			continue
		}
		snips := snippetsByRef[ref]
		var fields []*search.SearchMatchTextField
		if field := trawlkit.NewSearchMatchTextFieldFromFTS5TextRuns("Title", store.ParseFTS5MarkedText(snips.titleSnippet)); field != nil {
			fields = append(fields, field)
		}
		if field := trawlkit.NewSearchMatchTextFieldFromFTS5TextRuns("Notes", store.ParseFTS5MarkedText(snips.notesSnippet)); field != nil {
			fields = append(fields, field)
		}
		if len(fields) == 0 {
			fields = append(fields, &search.SearchMatchTextField{
				SearchMatchTextFieldName: "Reminder",
				SearchMatchTextFragmentsInDisplayOrder: []*search.SearchMatchTextFragment{
					{SearchMatchTextFragmentContent: reminderConciseSummaryLine(item)},
				},
			})
		}

		var containers []string
		if item.listTitle != "" {
			containers = append(containers, item.listTitle)
		}
		response.TrawlerSearchMatchesInDisplayOrder = append(response.TrawlerSearchMatchesInDisplayOrder, &search.TrawlerSearchMatch{
			RecordAnchor:             trawlkit.NewRecordAnchorIdentifier(reminderDetailAnchorIdentifier),
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(item.reference),
			SearchMatchPresentation: &search.SearchMatchPresentation{
				MatchingRecordKindDisplayName:          "reminder",
				MatchingRecordDisplayName:              reminderDisplayTitle(item.title),
				MatchingRecordAssociatedTime:           reminderAssociatedTimeForDisplay(occurredUnix, !hasTimeOfDay, item.timeZone, item.utcOffsetSeconds),
				DigitalContainerNamesNearestToBroadest: containers,
				SearchMatchTextFieldsInDisplayOrder:    fields,
				MatchingRecordStatusLabels:             reminderStatusLabels(item),
			},
		})
	}

	sort.SliceStable(response.TrawlerSearchMatchesInDisplayOrder, func(i, j int) bool {
		leftTime := associatedTimeSortUnix(response.TrawlerSearchMatchesInDisplayOrder[i].GetSearchMatchPresentation().GetMatchingRecordAssociatedTime())
		rightTime := associatedTimeSortUnix(response.TrawlerSearchMatchesInDisplayOrder[j].GetSearchMatchPresentation().GetMatchingRecordAssociatedTime())
		return leftTime > rightTime
	})
	response.TotalSearchMatches = uint64(len(response.TrawlerSearchMatchesInDisplayOrder))
	if query.Limit > 0 && len(response.TrawlerSearchMatchesInDisplayOrder) > query.Limit {
		response.TrawlerSearchMatchesInDisplayOrder = response.TrawlerSearchMatchesInDisplayOrder[:query.Limit]
		response.MoreSearchMatchesExist = true
	}
	return response, nil
}

func associatedTimeSortUnix(associated *presentation.ArchiveRecordAssociatedTimeForDisplay) int64 {
	if associated == nil {
		return 0
	}
	if exact := associated.GetExactTime(); exact != nil {
		return exact.AsTime().Unix()
	}
	if cal := associated.GetCalendarDate(); cal != nil {
		return time.Date(int(cal.GetCalendarYear()), time.Month(cal.GetCalendarMonthNumber()), int(cal.GetCalendarDayOfMonth()), 0, 0, 0, 0, time.UTC).Unix()
	}
	return 0
}

func (*App) RecordSuccessfullyCompletedArchiveUpdate(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) error {
	return recordRemindersUpdateCompletion(ctx, req.OpenedTrawlerArchiveStore.DB())
}

func runRemindersListCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	completedOnly bool,
	includeAll bool,
	listNameFilter string,
	limit int,
) (*command.TrawlerCommandResponse, error) {
	if limit < 1 {
		return nil, errors.New("limit must be at least 1")
	}
	if completedOnly && includeAll {
		return nil, errors.New("use either --completed or --all, not both")
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
		return nil, err
	}

	var whereClauses []string
	var args []any

	switch {
	case completedOnly:
		whereClauses = append(whereClauses, "completed=1")
	case !includeAll:
		whereClauses = append(whereClauses, "completed=0")
	}

	if trimmedList := strings.TrimSpace(listNameFilter); trimmedList != "" {
		matchedListIDs, matchedExactTitle, err := resolveReminderListFilter(ctx, db, trimmedList)
		if err != nil {
			return nil, err
		}
		if len(matchedListIDs) > 0 {
			placeholders := make([]string, len(matchedListIDs))
			for idx, id := range matchedListIDs {
				placeholders[idx] = "?"
				args = append(args, string(id))
			}
			whereClauses = append(whereClauses, "(list_canonical_identifier IN ("+strings.Join(placeholders, ",")+") OR lower(list_title)=lower(?))")
			args = append(args, matchedExactTitle)
		} else {
			whereClauses = append(whereClauses, "lower(list_title)=lower(?)")
			args = append(args, trimmedList)
		}
	}

	whereSQL := ""
	if len(whereClauses) > 0 {
		whereSQL = "WHERE " + strings.Join(whereClauses, " AND ")
	}

	var totalCount uint64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM reminders_items "+whereSQL, args...).Scan(&totalCount); err != nil {
		return nil, err
	}

	orderSQL := "ORDER BY CASE WHEN due_unix > 0 THEN 0 ELSE 1 END ASC, due_unix ASC, flagged DESC, CASE WHEN priority = 0 THEN 99 ELSE priority END ASC, last_modified_unix DESC, created_unix DESC"
	emptyText := "No open reminders are archived."
	switch {
	case completedOnly:
		orderSQL = "ORDER BY completed_unix DESC, last_modified_unix DESC, created_unix DESC"
		emptyText = "No completed reminders are archived."
	case includeAll:
		orderSQL = "ORDER BY completed ASC, CASE WHEN due_unix > 0 THEN 0 ELSE 1 END ASC, due_unix ASC, completed_unix DESC, last_modified_unix DESC"
		emptyText = "No reminders are archived yet."
	}

	queryArgs := append(append([]any(nil), args...), limit)
	items, err := readStoredReminderItems(ctx, db, whereSQL+" "+orderSQL+" LIMIT ?", queryArgs...)
	if err != nil {
		return nil, err
	}
	return buildRemindersListPresentation(items, totalCount, emptyText), nil
}

func resolveReminderListFilter(
	ctx context.Context,
	db *sql.DB,
	listNameQuery string,
) ([]ReminderListCanonicalIdentifier, string, error) {
	lists, err := readStoredReminderLists(ctx, db, "ORDER BY lower(title) ASC")
	if err != nil {
		return nil, "", err
	}
	normalizedQuery := strings.ToLower(strings.TrimSpace(listNameQuery))
	var exactMatches []ReminderListCanonicalIdentifier
	var substringMatches []ReminderListCanonicalIdentifier
	for _, list := range lists {
		normalizedTitle := strings.ToLower(strings.TrimSpace(list.title))
		if normalizedTitle == normalizedQuery {
			exactMatches = append(exactMatches, list.canonicalIdentifier)
		} else if strings.Contains(normalizedTitle, normalizedQuery) {
			substringMatches = append(substringMatches, list.canonicalIdentifier)
		}
	}
	if len(exactMatches) > 0 {
		return exactMatches, listNameQuery, nil
	}
	return substringMatches, listNameQuery, nil
}

func runReminderListsCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
) (*command.TrawlerCommandResponse, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureRemindersArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	lists, err := readStoredReminderLists(ctx, db, "ORDER BY lower(title) ASC, canonical_identifier ASC")
	if err != nil {
		return nil, err
	}

	type countPair struct {
		open      uint64
		completed uint64
	}
	countsByListID := map[ReminderListCanonicalIdentifier]countPair{}
	rows, err := db.QueryContext(ctx, `
		SELECT list_canonical_identifier,
			COALESCE(SUM(CASE WHEN completed=0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN completed=1 THEN 1 ELSE 0 END), 0)
		FROM reminders_items
		GROUP BY list_canonical_identifier`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var listID string
		var openCount, completedCount uint64
		if err := rows.Scan(&listID, &openCount, &completedCount); err != nil {
			_ = rows.Close()
			return nil, err
		}
		countsByListID[ReminderListCanonicalIdentifier(listID)] = countPair{
			open:      openCount,
			completed: completedCount,
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	seenListIDs := map[ReminderListCanonicalIdentifier]bool{}
	summaries := make([]reminderListSummaryRow, 0, len(lists)+1)
	for index := range lists {
		list := lists[index]
		seenListIDs[list.canonicalIdentifier] = true
		counts := countsByListID[list.canonicalIdentifier]
		summaries = append(summaries, reminderListSummaryRow{
			list:           &list,
			displayTitle:   reminderListDisplayTitle(list.title),
			reference:      list.reference,
			openCount:      counts.open,
			completedCount: counts.completed,
			sourceLabel:    formatContributingSourceOriginsForDisplay(list.contributingSourceOrigins),
		})
	}

	// Include any reminders not associated with an explicit ReminderList row.
	var ungroupedOpen, ungroupedCompleted uint64
	for listID, counts := range countsByListID {
		if seenListIDs[listID] {
			continue
		}
		ungroupedOpen += counts.open
		ungroupedCompleted += counts.completed
	}
	if ungroupedOpen > 0 || ungroupedCompleted > 0 {
		summaries = append(summaries, reminderListSummaryRow{
			displayTitle:   "(No list)",
			openCount:      ungroupedOpen,
			completedCount: ungroupedCompleted,
		})
	}

	return buildReminderListsPresentation(summaries), nil
}
