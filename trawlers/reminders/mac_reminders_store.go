package reminders

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/reminders/proto/trawl/reminders"
	"github.com/opentrawl/opentrawl/trawlkit/cache"
	"github.com/opentrawl/opentrawl/trawlkit/store"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	appleCoreDataUnixEpochOffsetSeconds = 978307200
	macRemindersStoresRelativeDirectory = "Library/Group Containers/group.com.apple.reminders/Container_v1/Stores"
)

type localMacRemindersSnapshot struct {
	storeFound                 bool
	lists                      []*contract.ReminderList
	reminders                  []*contract.ReminderItem
	deletedExternalIdentifiers []string
}

func defaultMacRemindersStoresDirectory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, macRemindersStoresRelativeDirectory), nil
}

// readLocalMacRemindersStores copies each local macOS Apple Reminders SQLite
// store (Data-*.sqlite) into an isolated temporary snapshot and reads lists and
// reminders strictly read-only. Missing directories return storeFound=false
// with a nil error so iPhone-only users are never blocked.
func readLocalMacRemindersStores(ctx context.Context, storesDirectory string) (localMacRemindersSnapshot, error) {
	if strings.TrimSpace(storesDirectory) == "" {
		var err error
		storesDirectory, err = defaultMacRemindersStoresDirectory()
		if err != nil {
			return localMacRemindersSnapshot{}, err
		}
	}
	entries, err := os.ReadDir(storesDirectory)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return localMacRemindersSnapshot{storeFound: false}, nil
		}
		return localMacRemindersSnapshot{}, err
	}

	var sqlitePaths []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "Data-") && strings.HasSuffix(name, ".sqlite") {
			sqlitePaths = append(sqlitePaths, filepath.Join(storesDirectory, name))
		}
	}
	sort.Strings(sqlitePaths)
	if len(sqlitePaths) == 0 {
		return localMacRemindersSnapshot{storeFound: false}, nil
	}

	result := localMacRemindersSnapshot{storeFound: true}
	for _, sourcePath := range sqlitePaths {
		if err := ctx.Err(); err != nil {
			return localMacRemindersSnapshot{}, err
		}
		storeData, err := readSingleMacRemindersSQLiteStore(ctx, sourcePath)
		if err != nil {
			return localMacRemindersSnapshot{}, fmt.Errorf("read Mac Reminders store %s: %w", filepath.Base(sourcePath), err)
		}
		result.lists = append(result.lists, storeData.lists...)
		result.reminders = append(result.reminders, storeData.reminders...)
		result.deletedExternalIdentifiers = append(result.deletedExternalIdentifiers, storeData.deletedExternalIdentifiers...)
	}
	return result, nil
}

func readSingleMacRemindersSQLiteStore(ctx context.Context, sourcePath string) (localMacRemindersSnapshot, error) {
	tempDir, err := os.MkdirTemp("", "opentrawl-reminders-snapshot-*")
	if err != nil {
		return localMacRemindersSnapshot{}, err
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	snap, err := cache.SnapshotSQLite(ctx, cache.SQLiteSnapshotOptions{
		SourcePath:     sourcePath,
		DestinationDir: tempDir,
		Name:           filepath.Base(sourcePath),
	})
	if err != nil {
		return localMacRemindersSnapshot{}, err
	}
	st, err := store.OpenForeignReadOnly(ctx, snap.Path)
	if err != nil {
		return localMacRemindersSnapshot{}, err
	}
	defer func() { _ = st.Close() }()

	db := st.DB()
	hasListsTable, err := sqliteTableExists(ctx, db, "ZREMCDBASELIST")
	if err != nil {
		return localMacRemindersSnapshot{}, err
	}
	hasRemindersTable, err := sqliteTableExists(ctx, db, "ZREMCDREMINDER")
	if err != nil {
		return localMacRemindersSnapshot{}, err
	}
	if !hasRemindersTable {
		return localMacRemindersSnapshot{}, nil
	}

	var out localMacRemindersSnapshot
	listByPK := map[int64]*contract.ReminderList{}
	deletedListPKs := map[int64]bool{}
	if hasListsTable {
		lists, pkMap, deletedPKs, err := readMacRemindersListsFromDB(ctx, db)
		if err != nil {
			return localMacRemindersSnapshot{}, err
		}
		out.lists = lists
		listByPK = pkMap
		deletedListPKs = deletedPKs
	}

	reminders, deletedIDs, err := readMacRemindersItemsFromDB(ctx, db, listByPK, deletedListPKs)
	if err != nil {
		return localMacRemindersSnapshot{}, err
	}
	out.reminders = reminders
	out.deletedExternalIdentifiers = deletedIDs
	return out, nil
}

func sqliteTableExists(ctx context.Context, db *sql.DB, tableName string) (bool, error) {
	var found string
	err := db.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name=?", tableName).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return found == tableName, nil
}

func readSQLiteTableColumns(ctx context.Context, db *sql.DB, tableName string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+store.QuoteIdent(tableName)+")")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns := map[string]bool{}
	for rows.Next() {
		var cid int64
		var name, colType string
		var notNull int64
		var defaultVal sql.NullString
		var pk int64
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); err != nil {
			return nil, err
		}
		columns[strings.ToUpper(name)] = true
	}
	return columns, rows.Err()
}

func optionalTextColumnExpr(columns map[string]bool, columnName string) string {
	if columns[strings.ToUpper(columnName)] {
		return "COALESCE(" + columnName + ", '')"
	}
	return "''"
}

func optionalIntColumnExpr(columns map[string]bool, columnName string) string {
	if columns[strings.ToUpper(columnName)] {
		return "COALESCE(" + columnName + ", 0)"
	}
	return "0"
}

func optionalNullableIntColumnExpr(columns map[string]bool, columnName string) string {
	if columns[strings.ToUpper(columnName)] {
		return columnName
	}
	return "NULL"
}

func optionalNullableFloatColumnExpr(columns map[string]bool, columnName string) string {
	if columns[strings.ToUpper(columnName)] {
		// CoreData declares date columns with SQLite type TIMESTAMP; casting to
		// REAL prevents go-sqlite3 from misinterpreting CoreData epoch seconds
		// as Unix timestamps in time.Time values.
		return "CAST(" + columnName + " AS REAL)"
	}
	return "NULL"
}

func readMacRemindersListsFromDB(
	ctx context.Context,
	db *sql.DB,
) (lists []*contract.ReminderList, listByPK map[int64]*contract.ReminderList, deletedPKs map[int64]bool, err error) {
	cols, err := readSQLiteTableColumns(ctx, db, "ZREMCDBASELIST")
	if err != nil {
		return nil, nil, nil, err
	}
	if !cols["Z_PK"] {
		return nil, map[int64]*contract.ReminderList{}, map[int64]bool{}, nil
	}

	query := "SELECT Z_PK, " +
		optionalTextColumnExpr(cols, "ZNAME") + ", " +
		optionalTextColumnExpr(cols, "ZEXTERNALIDENTIFIER") + ", " +
		optionalTextColumnExpr(cols, "ZCKIDENTIFIER") + ", " +
		optionalIntColumnExpr(cols, "ZMARKEDFORDELETION") + ", " +
		optionalIntColumnExpr(cols, "ZISGROUP") + ", " +
		optionalTextColumnExpr(cols, "ZSMARTLISTTYPE") + ", " +
		optionalNullableFloatColumnExpr(cols, "ZLASTUSERACCESSDATE") +
		" FROM ZREMCDBASELIST ORDER BY Z_PK"

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	listByPK = map[int64]*contract.ReminderList{}
	deletedPKs = map[int64]bool{}
	for rows.Next() {
		var pk int64
		var name, extID, ckID, smartListType string
		var markedForDeletion, isGroup int64
		var lastAccessCoreData sql.NullFloat64
		if err := rows.Scan(&pk, &name, &extID, &ckID, &markedForDeletion, &isGroup, &smartListType, &lastAccessCoreData); err != nil {
			return nil, nil, nil, err
		}
		if markedForDeletion != 0 {
			deletedPKs[pk] = true
			continue
		}
		if isGroup != 0 || strings.TrimSpace(smartListType) != "" {
			continue
		}
		name = strings.TrimSpace(name)
		extID = strings.TrimSpace(extID)
		ckID = strings.TrimSpace(ckID)
		if name == "" && extID == "" && ckID == "" {
			continue
		}
		list := &contract.ReminderList{
			ExternalIdentifier: extID,
			CloudkitIdentifier: ckID,
			Title:              name,
			SourceOrigin:       contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE,
			LastModifiedAt:     coreDataNullTimestamp(lastAccessCoreData),
		}
		lists = append(lists, list)
		listByPK[pk] = list
	}
	return lists, listByPK, deletedPKs, rows.Err()
}

type rawMacReminderRow struct {
	pk                    int64
	title                 string
	notes                 string
	completed             bool
	completionDate        sql.NullFloat64
	creationDate          sql.NullFloat64
	lastModifiedDate      sql.NullFloat64
	dueDate               sql.NullFloat64
	displayDate           sql.NullFloat64
	startDate             sql.NullFloat64
	allDay                bool
	displayDateAllDay     bool
	timeZone              string
	displayDateTimeZone   string
	flagged               bool
	priority              int32
	listPK                sql.NullInt64
	parentPK              sql.NullInt64
	ckParentIdentifier    string
	externalIdentifier    string
	daUniqueIdentifier    string
	cloudKitIdentifier    string
	icsURL                string
	markedForDeletion     bool
}

func readMacRemindersItemsFromDB(
	ctx context.Context,
	db *sql.DB,
	listByPK map[int64]*contract.ReminderList,
	deletedListPKs map[int64]bool,
) (items []*contract.ReminderItem, deletedIdentifiers []string, err error) {
	cols, err := readSQLiteTableColumns(ctx, db, "ZREMCDREMINDER")
	if err != nil {
		return nil, nil, err
	}
	if !cols["Z_PK"] {
		return nil, nil, nil
	}

	query := "SELECT Z_PK, " +
		optionalTextColumnExpr(cols, "ZTITLE") + ", " +
		optionalTextColumnExpr(cols, "ZNOTES") + ", " +
		optionalIntColumnExpr(cols, "ZCOMPLETED") + ", " +
		optionalNullableFloatColumnExpr(cols, "ZCOMPLETIONDATE") + ", " +
		optionalNullableFloatColumnExpr(cols, "ZCREATIONDATE") + ", " +
		optionalNullableFloatColumnExpr(cols, "ZLASTMODIFIEDDATE") + ", " +
		optionalNullableFloatColumnExpr(cols, "ZDUEDATE") + ", " +
		optionalNullableFloatColumnExpr(cols, "ZDISPLAYDATEDATE") + ", " +
		optionalNullableFloatColumnExpr(cols, "ZSTARTDATE") + ", " +
		optionalIntColumnExpr(cols, "ZALLDAY") + ", " +
		optionalIntColumnExpr(cols, "ZDISPLAYDATEISALLDAY") + ", " +
		optionalTextColumnExpr(cols, "ZTIMEZONE") + ", " +
		optionalTextColumnExpr(cols, "ZDISPLAYDATETIMEZONE") + ", " +
		optionalIntColumnExpr(cols, "ZFLAGGED") + ", " +
		optionalIntColumnExpr(cols, "ZPRIORITY") + ", " +
		optionalNullableIntColumnExpr(cols, "ZLIST") + ", " +
		optionalNullableIntColumnExpr(cols, "ZPARENTREMINDER") + ", " +
		optionalTextColumnExpr(cols, "ZCKPARENTREMINDERIDENTIFIER") + ", " +
		optionalTextColumnExpr(cols, "ZEXTERNALIDENTIFIER") + ", " +
		optionalTextColumnExpr(cols, "ZDACALENDARITEMUNIQUEIDENTIFIER") + ", " +
		optionalTextColumnExpr(cols, "ZCKIDENTIFIER") + ", " +
		optionalTextColumnExpr(cols, "ZICSURL") + ", " +
		optionalIntColumnExpr(cols, "ZMARKEDFORDELETION") +
		" FROM ZREMCDREMINDER ORDER BY Z_PK"

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	var rawRows []rawMacReminderRow
	canonicalIDByPK := map[int64]string{}
	for rows.Next() {
		var r rawMacReminderRow
		var completedInt, allDayInt, dispAllDayInt, flaggedInt, priorityInt, markedDelInt int64
		if err := rows.Scan(
			&r.pk,
			&r.title,
			&r.notes,
			&completedInt,
			&r.completionDate,
			&r.creationDate,
			&r.lastModifiedDate,
			&r.dueDate,
			&r.displayDate,
			&r.startDate,
			&allDayInt,
			&dispAllDayInt,
			&r.timeZone,
			&r.displayDateTimeZone,
			&flaggedInt,
			&priorityInt,
			&r.listPK,
			&r.parentPK,
			&r.ckParentIdentifier,
			&r.externalIdentifier,
			&r.daUniqueIdentifier,
			&r.cloudKitIdentifier,
			&r.icsURL,
			&markedDelInt,
		); err != nil {
			return nil, nil, err
		}
		r.completed = completedInt != 0
		r.allDay = allDayInt != 0
		r.displayDateAllDay = dispAllDayInt != 0
		r.flagged = flaggedInt != 0
		r.priority = int32(priorityInt)
		r.markedForDeletion = markedDelInt != 0
		rawRows = append(rawRows, r)

		if extOrCK := firstNonEmptyString(r.externalIdentifier, r.daUniqueIdentifier, r.cloudKitIdentifier); extOrCK != "" {
			canonicalIDByPK[r.pk] = extOrCK
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	for _, r := range rawRows {
		effectiveExternalID := firstNonEmptyString(r.externalIdentifier, r.daUniqueIdentifier)
		ckID := strings.TrimSpace(r.cloudKitIdentifier)
		if r.markedForDeletion || (r.listPK.Valid && deletedListPKs[r.listPK.Int64]) {
			if deletedID := firstNonEmptyString(effectiveExternalID, ckID); deletedID != "" {
				deletedIdentifiers = append(deletedIdentifiers, deletedID)
			}
			continue
		}
		if strings.TrimSpace(r.title) == "" && strings.TrimSpace(r.notes) == "" {
			continue
		}

		dueCore := r.dueDate
		allDay := r.allDay
		if !dueCore.Valid && r.displayDate.Valid {
			dueCore = r.displayDate
			allDay = r.displayDateAllDay || r.allDay
		}
		dueTimestamp := coreDataNullTimestamp(dueCore)
		timeZoneName := firstNonEmptyString(r.timeZone, r.displayDateTimeZone)
		utcOffsetSeconds := resolveUTCOffsetSeconds(dueTimestamp, timeZoneName)

		var listExternalID, listTitle string
		if r.listPK.Valid {
			if list, ok := listByPK[r.listPK.Int64]; ok {
				listExternalID = firstNonEmptyString(list.GetExternalIdentifier(), list.GetCloudkitIdentifier())
				listTitle = list.GetTitle()
			}
		}

		parentExternalID := strings.TrimSpace(r.ckParentIdentifier)
		if r.parentPK.Valid {
			if parentID, ok := canonicalIDByPK[r.parentPK.Int64]; ok {
				parentExternalID = parentID
			}
		}

		items = append(items, &contract.ReminderItem{
			ExternalIdentifier:               effectiveExternalID,
			CloudkitIdentifier:               ckID,
			ListExternalIdentifier:           listExternalID,
			ListTitle:                        listTitle,
			Title:                            strings.TrimSpace(r.title),
			Notes:                            strings.TrimSpace(r.notes),
			Completed:                        r.completed,
			CompletedAt:                      coreDataNullTimestamp(r.completionDate),
			CreatedAt:                        coreDataNullTimestamp(r.creationDate),
			LastModifiedAt:                   coreDataNullTimestamp(r.lastModifiedDate),
			DueAt:                            dueTimestamp,
			AllDay:                           allDay,
			TimeZone:                         timeZoneName,
			UtcOffsetSeconds:                 utcOffsetSeconds,
			Flagged:                          r.flagged,
			Priority:                         r.priority,
			ParentReminderExternalIdentifier: parentExternalID,
			Url:                              strings.TrimSpace(r.icsURL),
			StartAt:                          coreDataNullTimestamp(r.startDate),
			SourceOrigin:                     contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE,
		})
	}
	return items, deletedIdentifiers, nil
}

func coreDataNullTimestamp(value sql.NullFloat64) *timestamppb.Timestamp {
	if !value.Valid || math.IsNaN(value.Float64) || math.IsInf(value.Float64, 0) {
		return nil
	}
	unixSeconds, frac := math.Modf(value.Float64 + appleCoreDataUnixEpochOffsetSeconds)
	nanos := int64(math.Round(frac * 1e9))
	return timestamppb.New(time.Unix(int64(unixSeconds), nanos).UTC())
}

func resolveUTCOffsetSeconds(ts *timestamppb.Timestamp, timeZoneName string) int32 {
	timeZoneName = strings.TrimSpace(timeZoneName)
	if timeZoneName == "" || ts == nil || ts.CheckValid() != nil {
		return 0
	}
	loc, err := time.LoadLocation(timeZoneName)
	if err != nil {
		return 0
	}
	_, offset := ts.AsTime().In(loc).Zone()
	return int32(offset)
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
