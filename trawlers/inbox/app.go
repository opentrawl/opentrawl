package inbox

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
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"github.com/opentrawl/opentrawl/trawlkit/store"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type App struct{}

var (
	_ trawlkit.Trawler                                    = (*App)(nil)
	_ trawlkit.CanonicalRecordOpener                      = (*App)(nil)
	_ trawlkit.ArchiveIndexChangeExporter                 = (*App)(nil)
	_ trawlkit.Searcher                                   = (*App)(nil)
	_ trawlkit.Updater                                    = (*App)(nil)
	_ trawlkit.PluginCapabilityDeclarator                 = (*App)(nil)
	_ trawlkit.SuccessfullyCompletedArchiveUpdateRecorder = (*App)(nil)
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
		RegisteredTrawler:            trawlkit.NewRegisteredTrawlerIdentity(inboxRegisteredTrawlerName),
		RegisteredTrawlerCommandName: inboxRegisteredTrawlerName,
		RegisteredTrawlerDisplayName: "Inbox",
		RegisteredTrawlerBranding: &federation.TrawlerBranding{
			SymbolName:  "tray.and.arrow.down.fill",
			AccentColor: "#5856D6",
		},
		SourceFreshnessDependency: federation.SourceFreshnessDependency_SOURCE_FRESHNESS_DEPENDENCY_NONE,
		RegisteredTrawlerPrivacyBoundary: control.Privacy{
			Reads:           "Files, URLs, notes, and voice memos staged in imports/ or submitted with trawl inbox add.",
			LeavesMachine:   "Nothing.",
			NetworkRequests: "None.",
		},
	}
}

func (*App) TrawlerCommands() []trawlkit.TrawlerCommand {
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
		listUnfiled bool
		listStatus  string
		listLimit   int

		addTitle  string
		addNote   string
		addSource string
		addURL    string
		addText   string

		fileStatus string
		fileNote   string

		reextractAll bool
	)

	commands = append(commands,
		trawlkit.TrawlerCommand{
			TrawlerCommandName:               "list",
			TrawlerCommandHelpDescription:    "List archived inbox items, newest first",
			TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(flags *flag.FlagSet) {
				flags.BoolVar(&listUnfiled, "unfiled", false, "Show only unfiled inbox items")
				flags.StringVar(&listStatus, "status", "", "Filter by triage status: unfiled, filed, or archived")
				flags.IntVar(&listLimit, "limit", 30, "Maximum inbox items")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runInboxListCommand(ctx, req, listUnfiled, listStatus, listLimit)
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:                    "add",
			TrawlerCommandHelpDescription:         "Add a local file, URL, or note directly to the inbox archive",
			TrawlerCommandDiscoveryPlacement:      trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandPositionalArgumentNames: []string{"[PATH]"},
			TrawlerCommandChangesArchive:          true,
			TrawlerCommandArchiveAccess:           trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(flags *flag.FlagSet) {
				flags.StringVar(&addTitle, "title", "", "Optional display title for the inbox item")
				flags.StringVar(&addNote, "note", "", "Optional note describing why this item was dropped")
				flags.StringVar(&addSource, "source", "cli", "Source application name")
				flags.StringVar(&addURL, "url", "", "Optional source URL")
				flags.StringVar(&addText, "text", "", "Optional plain text body")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runInboxAddCommand(ctx, req, addTitle, addNote, addSource, addURL, addText)
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:                    "file",
			TrawlerCommandHelpDescription:         "Set triage status and optional note for an inbox item",
			TrawlerCommandDiscoveryPlacement:      trawlkit.TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp,
			TrawlerCommandPositionalArgumentNames: []string{"ITEM_ID"},
			TrawlerCommandChangesArchive:          true,
			TrawlerCommandArchiveAccess:           trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(flags *flag.FlagSet) {
				flags.StringVar(&fileStatus, "status", string(inboxTriageStatusFiled), "New triage status: filed, archived, or unfiled")
				flags.StringVar(&fileNote, "note", "", "Optional triage note")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runInboxFileCommand(ctx, req, fileStatus, fileNote)
			},
		},
		trawlkit.TrawlerCommand{
			TrawlerCommandName:                    "reextract",
			TrawlerCommandHelpDescription:         "Re-run local content extraction on one inbox item, pending/failed items, or all items",
			TrawlerCommandDiscoveryPlacement:      trawlkit.TrawlerCommandShownOnlyInTrawlerNamespaceHelp,
			TrawlerCommandPositionalArgumentNames: []string{"[ITEM_ID]"},
			TrawlerCommandChangesArchive:          true,
			TrawlerCommandArchiveAccess:           trawlkit.TrawlerCommandArchiveAccessRequired,
			RegisterTrawlerCommandFlags: func(flags *flag.FlagSet) {
				flags.BoolVar(&reextractAll, "all", false, "Re-run extraction on every archived inbox item")
			},
			ExecuteTrawlerCommand: func(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
				return runInboxReextractCommand(ctx, req, reextractAll)
			},
		},
	)
	return commands
}

func runInboxListCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	onlyUnfiled bool,
	statusRaw string,
	limit int,
) (*command.TrawlerCommandResponse, error) {
	if limit < 1 {
		return nil, errors.New("limit must be at least 1")
	}
	var statusFilter inboxTriageStatus
	if strings.TrimSpace(statusRaw) != "" {
		parsed, err := parseInboxTriageStatus(statusRaw)
		if err != nil {
			return nil, err
		}
		if onlyUnfiled && parsed != inboxTriageStatusUnfiled {
			return nil, errors.New("--unfiled cannot be combined with a non-unfiled --status")
		}
		statusFilter = parsed
	} else if onlyUnfiled {
		statusFilter = inboxTriageStatusUnfiled
	}

	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}

	var (
		items []storedInboxItemRecord
		err   error
	)
	if statusFilter != "" {
		items, err = readStoredInboxItemRecords(ctx, db,
			"WHERE COALESCE(t.triage_status, 'unfiled') = ? ORDER BY i.dropped_at_unix DESC LIMIT ?",
			string(statusFilter), limit)
	} else {
		items, err = readStoredInboxItemRecords(ctx, db,
			"ORDER BY i.dropped_at_unix DESC LIMIT ?", limit)
	}
	if err != nil {
		return nil, err
	}
	return buildInboxListPresentation(items, string(statusFilter)), nil
}

func runInboxAddCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	title string,
	userNote string,
	sourceApp string,
	sourceURL string,
	plainText string,
) (*command.TrawlerCommandResponse, error) {
	var filePath string
	if len(req.TrawlerCommandPositionalArguments) > 0 {
		filePath = req.TrawlerCommandPositionalArguments[0]
	}

	dropItem, hostname, err := buildInboxDropItemFromCLIAdd(filePath, title, userNote, sourceApp, sourceURL, plainText)
	if err != nil {
		return nil, err
	}

	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	archiveDir := inboxArchiveDirectoryForRequest(req)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	record, added, err := ingestInboxDropItem(ctx, tx, archiveDir, dropItem, hostname, time.Now().UTC(), "cli:add")
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if record.extraction.extractionStatus == inboxExtractionStatusPendingExtractor {
		record, _, err = runReextractionForSingleItem(ctx, db, archiveDir, record)
		if err != nil {
			return nil, err
		}
	}
	if err := recordInboxUpdateCompletion(ctx, db); err != nil {
		return nil, err
	}
	return buildInboxAddReportPresentation(record, !added, archiveDir), nil
}

func runInboxFileCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	statusRaw string,
	triageNote string,
) (*command.TrawlerCommandResponse, error) {
	if len(req.TrawlerCommandPositionalArguments) == 0 {
		return nil, errors.New("ITEM_ID is required")
	}
	triageStatus, err := parseInboxTriageStatus(statusRaw)
	if err != nil {
		return nil, err
	}

	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}

	itemID, err := resolveInboxItemIdentifierArgument(ctx, req, req.TrawlerCommandPositionalArguments[0])
	if err != nil {
		return nil, err
	}
	existing, found, err := readStoredInboxItemByIdentifier(ctx, db, itemID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("inbox item %q not found", itemID)
	}

	nowUnix := time.Now().UTC().Unix()
	nextNote := strings.TrimSpace(triageNote)
	if nextNote == "" {
		nextNote = existing.triage.triageNote
	}
	existing.triage = storedInboxItemTriage{
		triageStatus:  triageStatus,
		triageNote:    nextNote,
		triagedAtUnix: nowUnix,
	}
	existing.updatedAtUnix = nowUnix

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := upsertInboxItemTriageRecord(ctx, tx, existing.itemIdentifier, existing.triage); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE inbox_items SET updated_at_unix = ? WHERE item_identifier = ?", nowUnix, string(existing.itemIdentifier)); err != nil {
		return nil, err
	}
	if err := rebuildInboxItemSearchEntry(ctx, tx, existing); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if err := recordInboxUpdateCompletion(ctx, db); err != nil {
		return nil, err
	}
	return buildInboxFileReportPresentation(existing), nil
}

func runInboxReextractCommand(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	includeAll bool,
) (*command.TrawlerCommandResponse, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}

	var targetID inboxItemIdentifier
	if len(req.TrawlerCommandPositionalArguments) > 0 {
		if includeAll {
			return nil, errors.New("pass either ITEM_ID or --all, not both")
		}
		resolved, err := resolveInboxItemIdentifierArgument(ctx, req, req.TrawlerCommandPositionalArguments[0])
		if err != nil {
			return nil, err
		}
		targetID = resolved
	}

	archiveDir := inboxArchiveDirectoryForRequest(req)
	stats, err := reextractInboxItems(ctx, db, archiveDir, targetID, includeAll, false, nil)
	if err != nil {
		return nil, err
	}
	if err := recordInboxUpdateCompletion(ctx, db); err != nil {
		return nil, err
	}
	return buildInboxReextractReportPresentation(stats), nil
}

// resolveInboxItemIdentifierArgument accepts a bare item_id, a canonical
// inbox:item/<item_id> reference, or a globally routable short link (inbox:<alias>).
func resolveInboxItemIdentifierArgument(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	rawArgument string,
) (inboxItemIdentifier, error) {
	trimmed := strings.TrimSpace(rawArgument)
	if trimmed == "" {
		return "", errors.New("inbox item identifier is empty")
	}
	if id, ok := inboxItemIdentifierFromCanonicalReference(trimmed); ok {
		return id, nil
	}

	candidate, wasInboxLink, err := trawlkit.ReplaceGloballyRoutableTrawlLinkWithLocalShortReferenceForSelectedTrawlerOrKeepFreeFormArgument(
		trimmed,
		inboxRegisteredTrawlerName,
	)
	if err != nil {
		return "", err
	}
	if trawlkit.ValidShortRef(candidate) {
		matches, resolveErr := req.ResolveShortReference(ctx, trawlkit.NewLocalTrawlerShortReference(candidate))
		if resolveErr == nil && len(matches) > 0 {
			if id, ok := inboxItemIdentifierFromCanonicalReference(trawlkit.CanonicalArchiveRecordReferenceText(matches[0])); ok {
				return id, nil
			}
		} else if errors.Is(resolveErr, trawlkit.ErrUnknownShortRef) {
			if wasInboxLink {
				return "", fmt.Errorf("inbox link %q not found", trimmed)
			}
		} else if resolveErr != nil {
			return "", resolveErr
		}
	}

	normalized := strings.ToLower(strings.TrimSpace(candidate))
	if !safeInboxClientIdentifierPattern.MatchString(normalized) {
		return "", fmt.Errorf("invalid inbox item identifier %q", trimmed)
	}
	return inboxItemIdentifier(normalized), nil
}

func (*App) Status(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*status.TrawlerStatusResponse, error) {
	response := &status.TrawlerStatusResponse{TrawlerArchiveStatus: &status.TrawlerArchiveStatus{}}
	if req.OpenedTrawlerArchiveStore == nil {
		return response, nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}

	var totalItems uint64
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM inbox_items").Scan(&totalItems); err != nil {
		return nil, err
	}

	triageCounts := map[inboxTriageStatus]uint64{}
	triageRows, err := db.QueryContext(ctx, "SELECT triage_status, count(*) FROM inbox_item_triage GROUP BY triage_status")
	if err != nil {
		return nil, err
	}
	for triageRows.Next() {
		var statusName string
		var count uint64
		if err := triageRows.Scan(&statusName, &count); err != nil {
			_ = triageRows.Close()
			return nil, err
		}
		triageCounts[inboxTriageStatus(statusName)] = count
	}
	if err := triageRows.Err(); err != nil {
		_ = triageRows.Close()
		return nil, err
	}
	_ = triageRows.Close()

	extractionCounts := map[inboxExtractionStatus]uint64{}
	extractionRows, err := db.QueryContext(ctx, "SELECT extraction_status, count(*) FROM inbox_item_extractions GROUP BY extraction_status")
	if err != nil {
		return nil, err
	}
	for extractionRows.Next() {
		var statusName string
		var count uint64
		if err := extractionRows.Scan(&statusName, &count); err != nil {
			_ = extractionRows.Close()
			return nil, err
		}
		extractionCounts[inboxExtractionStatus(statusName)] = count
	}
	if err := extractionRows.Err(); err != nil {
		_ = extractionRows.Close()
		return nil, err
	}
	_ = extractionRows.Close()

	appendCount := func(name, display string, count uint64, alwaysShow bool) {
		if !alwaysShow && count == 0 {
			return
		}
		response.TrawlerArchiveStatus.ArchiveContentCountsAfterLastSuccessfullyCompletedUpdate = append(
			response.TrawlerArchiveStatus.ArchiveContentCountsAfterLastSuccessfullyCompletedUpdate,
			&status.ArchiveContentCountAfterLastSuccessfullyCompletedUpdate{
				ArchiveContentKindName:        name,
				ArchiveContentKindDisplayName: display,
				ArchiveContentCount:           count,
			},
		)
	}
	appendCount("items", "items", totalItems, true)
	appendCount(string(inboxTriageStatusUnfiled), "unfiled", triageCounts[inboxTriageStatusUnfiled], true)
	appendCount(string(inboxTriageStatusFiled), "filed", triageCounts[inboxTriageStatusFiled], false)
	appendCount(string(inboxTriageStatusArchived), "archived", triageCounts[inboxTriageStatusArchived], false)
	appendCount("pending_extractor", "pending extraction", extractionCounts[inboxExtractionStatusPendingExtractor], false)
	appendCount("failed_extraction", "failed extraction", extractionCounts[inboxExtractionStatusFailed], false)

	var completedText string
	if err := db.QueryRowContext(ctx, "SELECT completed_time FROM inbox_update_completion WHERE singleton = 1").Scan(&completedText); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if completedText != "" {
		completed := &timestamppb.Timestamp{}
		if err := prototext.Unmarshal([]byte(completedText), completed); err != nil {
			return nil, err
		}
		response.TrawlerArchiveStatus.LastSuccessfullyCompletedArchiveUpdateTime = completed
	}

	var newestDroppedUnix sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT max(dropped_at_unix) FROM inbox_items").Scan(&newestDroppedUnix); err != nil {
		return nil, err
	}
	if newestDroppedUnix.Valid && newestDroppedUnix.Int64 > 0 {
		response.TrawlerArchiveStatus.NewestArchivedRecordTime = timestamppb.New(time.Unix(newestDroppedUnix.Int64, 0).UTC())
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
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	refText := trawlkit.CanonicalArchiveRecordReferenceText(canonicalReference)
	itemID, ok := inboxItemIdentifierFromCanonicalReference(refText)
	if !ok {
		return nil, fmt.Errorf("invalid inbox record reference %q", refText)
	}
	item, found, err := readStoredInboxItemByIdentifier(ctx, db, itemID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("inbox item %q not found", itemID)
	}
	archiveDir := inboxArchiveDirectoryForRequest(req)
	return &open.OpenRecord{
		RecordTrawler:            trawlkit.NewRegisteredTrawlerIdentity(inboxRegisteredTrawlerName),
		CanonicalRecordReference: canonicalReference,
		TypedOpenedRecord: &open.OpenRecord_TrawlerSpecificOpenedRecordPresentation{
			TrawlerSpecificOpenedRecordPresentation: buildOpenedInboxItemPresentation(item, archiveDir),
		},
	}, nil
}

// Search is the per-trawler fallback search used when core index.db is
// unavailable. Normal searches read index.db populated by ExportArchiveIndexChanges.
func (*App) Search(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, query trawlkit.Query) (*search.TrawlerSearchResponse, error) {
	response := &search.TrawlerSearchResponse{}
	if strings.TrimSpace(query.Text) == "" || query.PersonFilter.ResolvedPersonFilter() != nil || query.PersonFilter.UnresolvedPersonFilterText() != "" {
		return response, nil
	}
	ftsQuery := store.FTS5TokenQuery(query.Text)
	if ftsQuery == "" {
		return response, nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	if err := ensureInboxArchiveSchema(ctx, db); err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		"SELECT reference, "+store.FTS5MarkedSearchResultSnippetSQLExpression("inbox_search", 1)+" FROM inbox_search WHERE inbox_search MATCH ?",
		ftsQuery)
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

	for reference, snippet := range snippets {
		itemID, ok := inboxItemIdentifierFromCanonicalReference(reference)
		if !ok {
			continue
		}
		item, found, readErr := readStoredInboxItemByIdentifier(ctx, db, itemID)
		if readErr != nil || !found {
			continue
		}
		if (!query.After.IsZero() && item.droppedAtUnix < query.After.Unix()) ||
			(!query.Before.IsZero() && item.droppedAtUnix > query.Before.Unix()) {
			continue
		}
		pres := &search.SearchMatchPresentation{
			MatchingRecordKindDisplayName:       "Inbox",
			MatchingRecordDisplayName:           inboxItemDisplayTitle(item),
			MatchingRecordAssociatedTime:        inboxAssociatedTime(item.droppedAtUnix),
			MatchingRecordStatusLabels:          []string{inboxTriageStatusDisplayLabel(item.triage.triageStatus)},
			SearchMatchTextFieldsInDisplayOrder: []*search.SearchMatchTextField{trawlkit.NewSearchMatchTextFieldFromFTS5TextRuns("Inbox", store.ParseFTS5MarkedText(snippet))},
		}
		if ctxTitle := inboxItemSourceContext(item); ctxTitle != "" && ctxTitle != pres.MatchingRecordDisplayName {
			pres.DigitalContainerNamesNearestToBroadest = []string{ctxTitle}
		}
		response.TrawlerSearchMatchesInDisplayOrder = append(response.TrawlerSearchMatchesInDisplayOrder, &search.TrawlerSearchMatch{
			RecordAnchor:             trawlkit.NewRecordAnchorIdentifier(inboxDetailAnchorIdentifier),
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(item.canonicalReference),
			SearchMatchPresentation:  pres,
		})
	}

	sort.SliceStable(response.TrawlerSearchMatchesInDisplayOrder, func(i, j int) bool {
		return response.TrawlerSearchMatchesInDisplayOrder[i].GetSearchMatchPresentation().GetMatchingRecordAssociatedTime().GetExactTime().AsTime().After(
			response.TrawlerSearchMatchesInDisplayOrder[j].GetSearchMatchPresentation().GetMatchingRecordAssociatedTime().GetExactTime().AsTime())
	})
	response.TotalSearchMatches = uint64(len(response.TrawlerSearchMatchesInDisplayOrder))
	if query.Limit > 0 && len(response.TrawlerSearchMatchesInDisplayOrder) > query.Limit {
		response.TrawlerSearchMatchesInDisplayOrder = response.TrawlerSearchMatchesInDisplayOrder[:query.Limit]
		response.MoreSearchMatchesExist = true
	}
	return response, nil
}

func (*App) RecordSuccessfullyCompletedArchiveUpdate(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) error {
	return recordInboxUpdateCompletion(ctx, req.OpenedTrawlerArchiveStore.DB())
}
