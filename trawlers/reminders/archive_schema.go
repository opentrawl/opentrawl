// Package reminders archives Apple Reminders from local macOS Reminders SQLite
// snapshots and incremental iPhone EventKit export batches into one canonical
// local SQLite archive and exports reminder records into the unified OpenTrawl
// search index.
package reminders

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	contract "github.com/opentrawl/opentrawl/trawlers/reminders/proto/trawl/reminders"
	"github.com/opentrawl/opentrawl/trawlkit"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ReminderCanonicalIdentifier is the normalized, lowercased canonical key for
// one archived reminder across macOS Reminders SQLite and iPhone EventKit.
type ReminderCanonicalIdentifier string

// ReminderListCanonicalIdentifier is the normalized, lowercased canonical key
// for one archived reminder list across macOS Reminders SQLite and iPhone
// EventKit.
type ReminderListCanonicalIdentifier string

// ReminderPriorityLevel represents an Apple Reminders / RFC 5545 priority value
// (0 = none, 1-4 = high, 5 = medium, 6-9 = low).
type ReminderPriorityLevel int32

const (
	reminderReferencePrefix     = "reminders:reminder/"
	reminderListReferencePrefix = "reminders:list/"

	reminderImportBinaryProtobufFileName = "import.pb"
	reminderImportPrototextFileName      = "import.txtpb"
	reminderImportJSONFileName           = "import.json"
)

func (level ReminderPriorityLevel) displayLabel() string {
	switch {
	case level >= 1 && level <= 4:
		return "High"
	case level == 5:
		return "Medium"
	case level >= 6 && level <= 9:
		return "Low"
	default:
		return ""
	}
}

func reminderSourceOriginDisplayLabel(origin contract.ReminderSourceOrigin) string {
	switch origin {
	case contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE:
		return "Mac Reminders"
	case contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT:
		return "iPhone EventKit"
	case contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED:
		return ""
	default:
		return ""
	}
}

const remindersArchiveSchema = trawlkit.ArchiveIndexChangesSchema + `
CREATE TABLE IF NOT EXISTS reminders_lists (
  canonical_identifier TEXT PRIMARY KEY,
  reference TEXT NOT NULL UNIQUE,
  external_identifier TEXT NOT NULL DEFAULT '',
  cloudkit_identifier TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  color_hex TEXT NOT NULL DEFAULT '',
  account_name TEXT NOT NULL DEFAULT '',
  last_modified_unix INTEGER NOT NULL DEFAULT 0,
  source_origin TEXT NOT NULL DEFAULT '',
  contributing_source_origins TEXT NOT NULL DEFAULT '',
  device_name TEXT NOT NULL DEFAULT '',
  record BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_reminders_lists_title ON reminders_lists(title);

CREATE TABLE IF NOT EXISTS reminders_items (
  canonical_identifier TEXT PRIMARY KEY,
  reference TEXT NOT NULL UNIQUE,
  external_identifier TEXT NOT NULL DEFAULT '',
  cloudkit_identifier TEXT NOT NULL DEFAULT '',
  list_canonical_identifier TEXT NOT NULL DEFAULT '',
  list_title TEXT NOT NULL DEFAULT '',
  parent_canonical_identifier TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  notes TEXT NOT NULL DEFAULT '',
  completed INTEGER NOT NULL DEFAULT 0,
  completed_unix INTEGER NOT NULL DEFAULT 0,
  created_unix INTEGER NOT NULL DEFAULT 0,
  last_modified_unix INTEGER NOT NULL DEFAULT 0,
  due_unix INTEGER NOT NULL DEFAULT 0,
  all_day INTEGER NOT NULL DEFAULT 0,
  time_zone TEXT NOT NULL DEFAULT '',
  utc_offset_seconds INTEGER NOT NULL DEFAULT 0,
  flagged INTEGER NOT NULL DEFAULT 0,
  priority INTEGER NOT NULL DEFAULT 0,
  url TEXT NOT NULL DEFAULT '',
  start_unix INTEGER NOT NULL DEFAULT 0,
  source_origin TEXT NOT NULL DEFAULT '',
  contributing_source_origins TEXT NOT NULL DEFAULT '',
  device_name TEXT NOT NULL DEFAULT '',
  record BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_reminders_items_completed_due ON reminders_items(completed, due_unix);
CREATE INDEX IF NOT EXISTS idx_reminders_items_list ON reminders_items(list_canonical_identifier);
CREATE INDEX IF NOT EXISTS idx_reminders_items_parent ON reminders_items(parent_canonical_identifier);
CREATE INDEX IF NOT EXISTS idx_reminders_items_modified ON reminders_items(last_modified_unix DESC);

CREATE TABLE IF NOT EXISTS reminders_deletions (
  canonical_identifier TEXT PRIMARY KEY,
  deleted_at_unix_nanos INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS reminders_identifier_aliases (
  alias_key TEXT PRIMARY KEY,
  canonical_identifier TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_reminders_identifier_aliases_target ON reminders_identifier_aliases(canonical_identifier);

CREATE VIRTUAL TABLE IF NOT EXISTS reminders_search USING fts5(
  reference UNINDEXED,
  title,
  notes,
  list_title,
  metadata
);

CREATE TABLE IF NOT EXISTS reminders_imports (
  batch_name TEXT PRIMARY KEY,
  source_origin TEXT NOT NULL DEFAULT '',
  device_name TEXT NOT NULL DEFAULT '',
  imported_at TEXT NOT NULL DEFAULT '',
  records_added INTEGER NOT NULL DEFAULT 0,
  records_updated INTEGER NOT NULL DEFAULT 0,
  records_removed INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS reminders_update_completion (
  singleton INTEGER PRIMARY KEY,
  completed_time TEXT NOT NULL
);
`

type sqlQueryExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type storedReminderList struct {
	canonicalIdentifier       ReminderListCanonicalIdentifier
	reference                 string
	externalIdentifier        string
	cloudKitIdentifier        string
	title                     string
	colorHex                  string
	accountName               string
	lastModifiedUnix          int64
	sourceOrigin              contract.ReminderSourceOrigin
	contributingSourceOrigins []contract.ReminderSourceOrigin
	deviceName                string
	record                    *contract.ReminderList
}

type storedReminderItem struct {
	canonicalIdentifier       ReminderCanonicalIdentifier
	reference                 string
	externalIdentifier        string
	cloudKitIdentifier        string
	listCanonicalIdentifier   ReminderListCanonicalIdentifier
	listTitle                 string
	parentCanonicalIdentifier ReminderCanonicalIdentifier
	title                     string
	notes                     string
	completed                 bool
	completedUnix             int64
	createdUnix               int64
	lastModifiedUnix          int64
	dueUnix                   int64
	allDay                    bool
	timeZone                  string
	utcOffsetSeconds          int32
	flagged                   bool
	priority                  ReminderPriorityLevel
	url                       string
	startUnix                 int64
	sourceOrigin              contract.ReminderSourceOrigin
	contributingSourceOrigins []contract.ReminderSourceOrigin
	deviceName                string
	record                    *contract.ReminderItem
}

type remindersUpdateStatistics struct {
	listsAdded       uint64
	listsUpdated     uint64
	remindersAdded   uint64
	remindersUpdated uint64
	remindersRemoved uint64
}

func (s *remindersUpdateStatistics) merge(other remindersUpdateStatistics) {
	s.listsAdded += other.listsAdded
	s.listsUpdated += other.listsUpdated
	s.remindersAdded += other.remindersAdded
	s.remindersUpdated += other.remindersUpdated
	s.remindersRemoved += other.remindersRemoved
}

func ensureRemindersArchiveSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, remindersArchiveSchema)
	return err
}

func normalizeReminderLookupIdentifier(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func deterministicReminderContentHash(parts ...string) string {
	hasher := sha256.New()
	for _, part := range parts {
		_, _ = hasher.Write([]byte(part))
		_, _ = hasher.Write([]byte{0})
	}
	return hex.EncodeToString(hasher.Sum(nil))[:24]
}

func canonicalReminderListReference(id ReminderListCanonicalIdentifier) string {
	return reminderListReferencePrefix + string(id)
}

func canonicalReminderReference(id ReminderCanonicalIdentifier) string {
	return reminderReferencePrefix + string(id)
}

func computeReminderListCanonicalIdentifier(list *contract.ReminderList) ReminderListCanonicalIdentifier {
	if ext := normalizeReminderLookupIdentifier(list.GetExternalIdentifier()); ext != "" {
		return ReminderListCanonicalIdentifier(ext)
	}
	if ck := normalizeReminderLookupIdentifier(list.GetCloudkitIdentifier()); ck != "" {
		return ReminderListCanonicalIdentifier(ck)
	}
	normalizedTitle := strings.ToLower(strings.Join(strings.Fields(list.GetTitle()), " "))
	normalizedAccount := strings.ToLower(strings.Join(strings.Fields(list.GetAccountName()), " "))
	return ReminderListCanonicalIdentifier("hash-" + deterministicReminderContentHash("reminder-list", normalizedAccount, normalizedTitle))
}

func computeReminderItemContentHash(
	listCanonicalID ReminderListCanonicalIdentifier,
	item *contract.ReminderItem,
) string {
	listScope := string(listCanonicalID)
	if listScope == "" {
		listScope = normalizeReminderLookupIdentifier(item.GetListTitle())
	}
	normalizedTitle := strings.ToLower(strings.Join(strings.Fields(item.GetTitle()), " "))
	createdUnix := timestampUnixSeconds(item.GetCreatedAt())
	return deterministicReminderContentHash("reminder-item", listScope, normalizedTitle, strconv.FormatInt(createdUnix, 10))
}

func computeReminderItemCanonicalIdentifier(
	listCanonicalID ReminderListCanonicalIdentifier,
	item *contract.ReminderItem,
) ReminderCanonicalIdentifier {
	if ext := normalizeReminderLookupIdentifier(item.GetExternalIdentifier()); ext != "" {
		return ReminderCanonicalIdentifier(ext)
	}
	if ck := normalizeReminderLookupIdentifier(item.GetCloudkitIdentifier()); ck != "" {
		return ReminderCanonicalIdentifier(ck)
	}
	return ReminderCanonicalIdentifier("hash-" + computeReminderItemContentHash(listCanonicalID, item))
}

func timestampUnixSeconds(ts *timestamppb.Timestamp) int64 {
	if ts == nil || ts.CheckValid() != nil {
		return 0
	}
	return ts.AsTime().Unix()
}

func normalizeReminderSourceOrigin(
	origin contract.ReminderSourceOrigin,
	fallback contract.ReminderSourceOrigin,
) contract.ReminderSourceOrigin {
	if origin == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED {
		return fallback
	}
	return origin
}

func parseReminderSourceOrigin(raw string) contract.ReminderSourceOrigin {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED
	}
	if value, ok := contract.ReminderSourceOrigin_value[trimmed]; ok {
		return contract.ReminderSourceOrigin(value)
	}
	return contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED
}

func parseContributingSourceOrigins(raw string) []contract.ReminderSourceOrigin {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := map[contract.ReminderSourceOrigin]struct{}{}
	var origins []contract.ReminderSourceOrigin
	for _, part := range strings.Split(raw, ",") {
		origin := parseReminderSourceOrigin(part)
		if origin == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED {
			continue
		}
		if _, dup := seen[origin]; dup {
			continue
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	sort.Slice(origins, func(i, j int) bool { return origins[i].String() < origins[j].String() })
	return origins
}

func mergeContributingSourceOrigins(
	existing []contract.ReminderSourceOrigin,
	incoming contract.ReminderSourceOrigin,
) string {
	seen := map[contract.ReminderSourceOrigin]struct{}{}
	for _, origin := range existing {
		if origin != contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED {
			seen[origin] = struct{}{}
		}
	}
	if incoming != contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED {
		seen[incoming] = struct{}{}
	}
	merged := make([]string, 0, len(seen))
	for origin := range seen {
		merged = append(merged, origin.String())
	}
	sort.Strings(merged)
	return strings.Join(merged, ",")
}

func formatContributingSourceOriginsForDisplay(origins []contract.ReminderSourceOrigin) string {
	if len(origins) == 0 {
		return ""
	}
	labels := make([]string, 0, len(origins))
	for _, origin := range origins {
		if label := reminderSourceOriginDisplayLabel(origin); label != "" {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, ", ")
}

// Only identifiers observed together connect two source identities. Recurring
// reminders can share a title, list and creation timestamp but have distinct IDs.
func resolveReminderIdentifiers(ctx context.Context, tx *sql.Tx, prefix, externalID, cloudID, fallback string) (string, error) {
	externalID = normalizeReminderLookupIdentifier(externalID)
	cloudID = normalizeReminderLookupIdentifier(cloudID)
	if externalID == cloudID {
		cloudID = ""
	}
	var target string
	var missing []string
	for _, id := range []string{externalID, cloudID} {
		if id == "" {
			continue
		}
		key := prefix + id
		var known string
		err := tx.QueryRowContext(ctx, "SELECT canonical_identifier FROM reminders_identifier_aliases WHERE alias_key=?", key).Scan(&known)
		if errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, key)
		} else if err != nil {
			return "", err
		} else if target == "" {
			target = known
		}
	}
	if target == "" {
		target = fallback
	}
	for _, key := range missing {
		if _, err := tx.ExecContext(ctx, "INSERT INTO reminders_identifier_aliases(alias_key,canonical_identifier) VALUES(?,?)", key, target); err != nil {
			return "", err
		}
	}
	return target, nil
}

func reminderIdentifierForReference(ctx context.Context, tx *sql.Tx, prefix, identifier string) (string, error) {
	id := normalizeReminderLookupIdentifier(identifier)
	if id == "" {
		return "", nil
	}
	var target string
	err := tx.QueryRowContext(ctx, "SELECT canonical_identifier FROM reminders_identifier_aliases WHERE alias_key=?", prefix+id).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return target, err
}

func upsertDeduplicatedReminderList(
	ctx context.Context,
	runner *sql.Tx,
	incoming *contract.ReminderList,
	defaultOrigin contract.ReminderSourceOrigin,
	deviceName string,
) (canonicalID ReminderListCanonicalIdentifier, added bool, updated bool, err error) {
	if incoming == nil {
		return "", false, false, nil
	}
	cloned := proto.Clone(incoming).(*contract.ReminderList)
	cloned.Title = strings.TrimSpace(cloned.GetTitle())
	cloned.ExternalIdentifier = strings.TrimSpace(cloned.GetExternalIdentifier())
	cloned.CloudkitIdentifier = strings.TrimSpace(cloned.GetCloudkitIdentifier())
	cloned.ColorHex = strings.TrimSpace(cloned.GetColorHex())
	cloned.AccountName = strings.TrimSpace(cloned.GetAccountName())
	origin := normalizeReminderSourceOrigin(cloned.GetSourceOrigin(), defaultOrigin)
	cloned.SourceOrigin = origin

	target, err := resolveReminderIdentifiers(ctx, runner, reminderListReferencePrefix, cloned.GetExternalIdentifier(), cloned.GetCloudkitIdentifier(), string(computeReminderListCanonicalIdentifier(cloned)))
	if err != nil {
		return "", false, false, err
	}
	canonicalID = ReminderListCanonicalIdentifier(target)

	existing, exists, err := readStoredReminderListByCanonicalID(ctx, runner, canonicalID)
	if err != nil {
		return "", false, false, err
	}

	mergedRecord := cloned
	mergedDevice := strings.TrimSpace(deviceName)
	contributingOrigins := mergeContributingSourceOrigins(nil, origin)

	if exists {
		contributingOrigins = mergeContributingSourceOrigins(existing.contributingSourceOrigins, origin)
		incomingWins := preferReminderObservation(existing.record.GetLastModifiedAt(), cloned.GetLastModifiedAt(), existing.sourceOrigin, origin)
		mergedRecord = mergeReminderListRecords(existing.record, cloned, incomingWins)
		if mergedDevice == "" || (!incomingWins && existing.deviceName != "") {
			mergedDevice = existing.deviceName
		}
		if proto.Equal(existing.record, mergedRecord) &&
			mergeContributingSourceOrigins(existing.contributingSourceOrigins, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED) == contributingOrigins &&
			existing.deviceName == mergedDevice {
			return canonicalID, false, false, nil
		}
		updated = true
	} else {
		added = true
	}

	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(mergedRecord)
	if err != nil {
		return "", false, false, err
	}
	ref := canonicalReminderListReference(canonicalID)
	mergedLastMod := timestampUnixSeconds(mergedRecord.GetLastModifiedAt())
	if _, err := runner.ExecContext(ctx, `
		INSERT INTO reminders_lists(
			canonical_identifier, reference, external_identifier, cloudkit_identifier,
			title, color_hex, account_name, last_modified_unix,
			source_origin, contributing_source_origins, device_name, record
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(canonical_identifier) DO UPDATE SET
			external_identifier=excluded.external_identifier,
			cloudkit_identifier=excluded.cloudkit_identifier,
			title=excluded.title,
			color_hex=excluded.color_hex,
			account_name=excluded.account_name,
			last_modified_unix=excluded.last_modified_unix,
			source_origin=excluded.source_origin,
			contributing_source_origins=excluded.contributing_source_origins,
			device_name=excluded.device_name,
			record=excluded.record`,
		string(canonicalID),
		ref,
		mergedRecord.GetExternalIdentifier(),
		mergedRecord.GetCloudkitIdentifier(),
		mergedRecord.GetTitle(),
		mergedRecord.GetColorHex(),
		mergedRecord.GetAccountName(),
		mergedLastMod,
		mergedRecord.GetSourceOrigin().String(),
		contributingOrigins,
		mergedDevice,
		encoded,
	); err != nil {
		return "", false, false, err
	}

	if err := trawlkit.RecordArchiveIndexChange(ctx, runner, trawlkit.NewCanonicalArchiveRecordReference(ref), false); err != nil {
		return "", false, false, err
	}
	return canonicalID, added, updated, nil
}

func mergeReminderListRecords(existing, incoming *contract.ReminderList, incomingWins bool) *contract.ReminderList {
	winner := proto.Clone(existing).(*contract.ReminderList)
	loser := incoming
	if incomingWins {
		winner = proto.Clone(incoming).(*contract.ReminderList)
		loser = existing
	}
	if winner.GetExternalIdentifier() == "" {
		winner.ExternalIdentifier = loser.GetExternalIdentifier()
	}
	if winner.GetCloudkitIdentifier() == "" {
		winner.CloudkitIdentifier = loser.GetCloudkitIdentifier()
	}
	if winner.GetTitle() == "" {
		winner.Title = loser.GetTitle()
	}
	if winner.GetColorHex() == "" {
		winner.ColorHex = loser.GetColorHex()
	}
	if winner.GetAccountName() == "" {
		winner.AccountName = loser.GetAccountName()
	}
	if winner.GetLastModifiedAt() == nil {
		winner.LastModifiedAt = loser.GetLastModifiedAt()
	}
	if winner.GetSourceOrigin() == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED {
		winner.SourceOrigin = loser.GetSourceOrigin()
	}
	return winner
}

func upsertDeduplicatedReminderItem(
	ctx context.Context,
	runner *sql.Tx,
	incoming *contract.ReminderItem,
	defaultOrigin contract.ReminderSourceOrigin,
	deviceName string,
) (canonicalID ReminderCanonicalIdentifier, added bool, updated bool, err error) {
	if incoming == nil {
		return "", false, false, nil
	}
	cloned := proto.Clone(incoming).(*contract.ReminderItem)
	cloned.Title = strings.TrimSpace(cloned.GetTitle())
	cloned.Notes = strings.TrimSpace(cloned.GetNotes())
	cloned.ExternalIdentifier = strings.TrimSpace(cloned.GetExternalIdentifier())
	cloned.CloudkitIdentifier = strings.TrimSpace(cloned.GetCloudkitIdentifier())
	cloned.ListExternalIdentifier = strings.TrimSpace(cloned.GetListExternalIdentifier())
	cloned.ListTitle = strings.TrimSpace(cloned.GetListTitle())
	cloned.ParentReminderExternalIdentifier = strings.TrimSpace(cloned.GetParentReminderExternalIdentifier())
	cloned.TimeZone = strings.TrimSpace(cloned.GetTimeZone())
	cloned.Url = strings.TrimSpace(cloned.GetUrl())
	origin := normalizeReminderSourceOrigin(cloned.GetSourceOrigin(), defaultOrigin)
	cloned.SourceOrigin = origin

	listID, err := reminderIdentifierForReference(ctx, runner, reminderListReferencePrefix, cloned.GetListExternalIdentifier())
	if err != nil {
		return "", false, false, err
	}
	listCanonicalID := ReminderListCanonicalIdentifier(listID)
	if listCanonicalID != "" && cloned.GetListTitle() == "" {
		listRow, ok, err := readStoredReminderListByCanonicalID(ctx, runner, listCanonicalID)
		if err != nil {
			return "", false, false, err
		}
		if ok {
			cloned.ListTitle = listRow.title
		}
	}

	target, err := resolveReminderIdentifiers(ctx, runner, reminderReferencePrefix, cloned.GetExternalIdentifier(), cloned.GetCloudkitIdentifier(), string(computeReminderItemCanonicalIdentifier(listCanonicalID, cloned)))
	if err != nil {
		return "", false, false, err
	}
	canonicalID = ReminderCanonicalIdentifier(target)
	parentID, err := reminderIdentifierForReference(ctx, runner, reminderReferencePrefix, cloned.GetParentReminderExternalIdentifier())
	if err != nil {
		return "", false, false, err
	}
	parentCanonicalID := ReminderCanonicalIdentifier(parentID)

	existing, exists, err := readStoredReminderItemByCanonicalID(ctx, runner, canonicalID)
	if err != nil {
		return "", false, false, err
	}

	if !exists {
		var deletedAt int64
		err := runner.QueryRowContext(ctx, "SELECT deleted_at_unix_nanos FROM reminders_deletions WHERE canonical_identifier=?", canonicalID).Scan(&deletedAt)
		if err == nil && cloned.GetLastModifiedAt().AsTime().UnixNano() <= deletedAt {
			return canonicalID, false, false, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, false, err
		}
	}
	mergedRecord := cloned
	mergedListCanonicalID := listCanonicalID
	mergedParentCanonicalID := parentCanonicalID
	mergedDevice := strings.TrimSpace(deviceName)
	contributingOrigins := mergeContributingSourceOrigins(nil, origin)

	if exists {
		contributingOrigins = mergeContributingSourceOrigins(existing.contributingSourceOrigins, origin)
		incomingWins := preferReminderObservation(existing.record.GetLastModifiedAt(), cloned.GetLastModifiedAt(), existing.sourceOrigin, origin)
		mergedRecord = mergeReminderItemRecords(existing.record, cloned, incomingWins)
		if !incomingWins {
			mergedListCanonicalID = existing.listCanonicalIdentifier
		}
		if origin == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT ||
			(!incomingWins && existing.sourceOrigin == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE) {
			mergedParentCanonicalID = existing.parentCanonicalIdentifier
		}
		if mergedDevice == "" || (!incomingWins && existing.deviceName != "") {
			mergedDevice = existing.deviceName
		}
		if proto.Equal(existing.record, mergedRecord) &&
			existing.listCanonicalIdentifier == mergedListCanonicalID &&
			existing.parentCanonicalIdentifier == mergedParentCanonicalID &&
			mergeContributingSourceOrigins(existing.contributingSourceOrigins, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED) == contributingOrigins &&
			existing.deviceName == mergedDevice {
			return canonicalID, false, false, nil
		}
		updated = true
	} else {
		added = true
	}

	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(mergedRecord)
	if err != nil {
		return "", false, false, err
	}
	ref := canonicalReminderReference(canonicalID)
	if _, err := runner.ExecContext(ctx, `
		INSERT INTO reminders_items(
			canonical_identifier, reference, external_identifier, cloudkit_identifier,
			list_canonical_identifier, list_title, parent_canonical_identifier,
			title, notes, completed, completed_unix, created_unix, last_modified_unix,
			due_unix, all_day, time_zone, utc_offset_seconds,
			flagged, priority, url, start_unix,
			source_origin, contributing_source_origins, device_name, record
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(canonical_identifier) DO UPDATE SET
			external_identifier=excluded.external_identifier,
			cloudkit_identifier=excluded.cloudkit_identifier,
			list_canonical_identifier=excluded.list_canonical_identifier,
			list_title=excluded.list_title,
			parent_canonical_identifier=excluded.parent_canonical_identifier,
			title=excluded.title,
			notes=excluded.notes,
			completed=excluded.completed,
			completed_unix=excluded.completed_unix,
			created_unix=excluded.created_unix,
			last_modified_unix=excluded.last_modified_unix,
			due_unix=excluded.due_unix,
			all_day=excluded.all_day,
			time_zone=excluded.time_zone,
			utc_offset_seconds=excluded.utc_offset_seconds,
			flagged=excluded.flagged,
			priority=excluded.priority,
			url=excluded.url,
			start_unix=excluded.start_unix,
			source_origin=excluded.source_origin,
			contributing_source_origins=excluded.contributing_source_origins,
			device_name=excluded.device_name,
			record=excluded.record`,
		string(canonicalID),
		ref,
		mergedRecord.GetExternalIdentifier(),
		mergedRecord.GetCloudkitIdentifier(),
		string(mergedListCanonicalID),
		mergedRecord.GetListTitle(),
		string(mergedParentCanonicalID),
		mergedRecord.GetTitle(),
		mergedRecord.GetNotes(),
		boolToSQLiteInt(mergedRecord.GetCompleted()),
		timestampUnixSeconds(mergedRecord.GetCompletedAt()),
		timestampUnixSeconds(mergedRecord.GetCreatedAt()),
		timestampUnixSeconds(mergedRecord.GetLastModifiedAt()),
		timestampUnixSeconds(mergedRecord.GetDueAt()),
		boolToSQLiteInt(mergedRecord.GetAllDay()),
		mergedRecord.GetTimeZone(),
		mergedRecord.GetUtcOffsetSeconds(),
		boolToSQLiteInt(mergedRecord.GetFlagged()),
		mergedRecord.GetPriority(),
		mergedRecord.GetUrl(),
		timestampUnixSeconds(mergedRecord.GetStartAt()),
		mergedRecord.GetSourceOrigin().String(),
		contributingOrigins,
		mergedDevice,
		encoded,
	); err != nil {
		return "", false, false, err
	}

	if err := trawlkit.RecordArchiveIndexChange(ctx, runner, trawlkit.NewCanonicalArchiveRecordReference(ref), false); err != nil {
		return "", false, false, err
	}
	if err := refreshReminderFTSRow(ctx, runner, ref, mergedRecord, contributingOrigins); err != nil {
		return "", false, false, err
	}

	return canonicalID, added, updated, nil
}

func preferReminderObservation(previous, incoming *timestamppb.Timestamp, previousOrigin, incomingOrigin contract.ReminderSourceOrigin) bool {
	if order := incoming.AsTime().Compare(previous.AsTime()); order != 0 {
		return order > 0
	}
	// EventKit supplies the calendar components directly. Equal timestamps
	// must resolve the same way regardless of which device syncs first.
	return previousOrigin == incomingOrigin || incomingOrigin == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT
}

func mergeReminderItemRecords(existing, incoming *contract.ReminderItem, incomingWins bool) *contract.ReminderItem {
	winner, other := existing, incoming
	if incomingWins {
		winner, other = incoming, existing
	}
	merged := proto.Clone(winner).(*contract.ReminderItem)
	// An empty mutable field can be an intentional edit. Fill just immutable
	// identifiers and fields the winning source cannot observe.
	if merged.GetExternalIdentifier() == "" {
		merged.ExternalIdentifier = other.GetExternalIdentifier()
	}
	if merged.GetCloudkitIdentifier() == "" {
		merged.CloudkitIdentifier = other.GetCloudkitIdentifier()
	}
	if merged.GetCreatedAt() == nil {
		merged.CreatedAt = other.GetCreatedAt()
	}
	if merged.GetSourceOrigin() == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT {
		macFields := existing
		if incoming.GetSourceOrigin() == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_MAC_REMINDERS_SQLITE {
			macFields = incoming
		}
		merged.Flagged = macFields.GetFlagged()
		merged.ParentReminderExternalIdentifier = macFields.GetParentReminderExternalIdentifier()
	}
	return merged
}

func deleteReminderByIdentifier(ctx context.Context, runner *sql.Tx, canonicalID ReminderCanonicalIdentifier, deletedAt *timestamppb.Timestamp) (bool, error) {
	if canonicalID == "" {
		return false, nil
	}
	existing, found, err := readStoredReminderItemByCanonicalID(ctx, runner, canonicalID)
	if err != nil {
		return false, err
	}
	if found && existing.record.GetLastModifiedAt().AsTime().After(deletedAt.AsTime()) {
		return false, nil
	}
	// EventKit reports disappearance at snapshot time. Keep the deletion
	// across subsequent reads of a Mac store that has not caught up yet.
	if _, err := runner.ExecContext(ctx, `
		INSERT INTO reminders_deletions(canonical_identifier, deleted_at_unix_nanos) VALUES(?,?)
		ON CONFLICT(canonical_identifier) DO UPDATE SET deleted_at_unix_nanos=excluded.deleted_at_unix_nanos
		WHERE deleted_at_unix_nanos < excluded.deleted_at_unix_nanos`, canonicalID, deletedAt.AsTime().UnixNano()); err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	return deleteReminderByCanonicalID(ctx, runner, canonicalID)
}

func deleteReminderByCanonicalID(ctx context.Context, runner *sql.Tx, canonicalID ReminderCanonicalIdentifier) (bool, error) {
	ref := canonicalReminderReference(canonicalID)
	res, err := runner.ExecContext(ctx, "DELETE FROM reminders_items WHERE canonical_identifier=?", string(canonicalID))
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	if _, err := runner.ExecContext(ctx, "DELETE FROM reminders_search WHERE reference=?", ref); err != nil {
		return false, err
	}
	// Retain the explicit identifier aliases so a stale observation under
	// the other source's identifier still resolves to this deletion.
	return affected > 0, trawlkit.RecordArchiveIndexChange(ctx, runner, trawlkit.NewCanonicalArchiveRecordReference(ref), true)
}

func refreshReminderFTSRow(ctx context.Context, runner sqlQueryExecutor, reference string, item *contract.ReminderItem, contributingOrigins string) error {
	if _, err := runner.ExecContext(ctx, "DELETE FROM reminders_search WHERE reference=?", reference); err != nil {
		return err
	}
	metadata := reminderSearchableMetadata(item, parseContributingSourceOrigins(contributingOrigins))
	_, err := runner.ExecContext(
		ctx,
		"INSERT INTO reminders_search(reference, title, notes, list_title, metadata) VALUES(?,?,?,?,?)",
		reference,
		item.GetTitle(),
		item.GetNotes(),
		item.GetListTitle(),
		metadata,
	)
	return err
}

func reminderSearchableMetadata(item *contract.ReminderItem, origins []contract.ReminderSourceOrigin) string {
	var parts []string
	if item.GetCompleted() {
		parts = append(parts, "completed", "done")
	} else {
		parts = append(parts, "open", "incomplete")
	}
	if item.GetFlagged() {
		parts = append(parts, "flagged")
	}
	if priorityLabel := ReminderPriorityLevel(item.GetPriority()).displayLabel(); priorityLabel != "" {
		parts = append(parts, strings.ToLower(priorityLabel)+" priority")
	}
	if item.GetUrl() != "" {
		parts = append(parts, item.GetUrl())
	}
	if dueUnix := timestampUnixSeconds(item.GetDueAt()); dueUnix > 0 {
		parts = append(parts, time.Unix(dueUnix, 0).UTC().Format("2006-01-02"))
	}
	for _, origin := range origins {
		if label := reminderSourceOriginDisplayLabel(origin); label != "" {
			parts = append(parts, label)
		}
	}
	return strings.Join(parts, " ")
}

func readStoredReminderListByCanonicalID(ctx context.Context, runner sqlQueryExecutor, canonicalID ReminderListCanonicalIdentifier) (storedReminderList, bool, error) {
	rows, err := readStoredReminderLists(ctx, runner, "WHERE canonical_identifier=?", string(canonicalID))
	if err != nil {
		return storedReminderList{}, false, err
	}
	if len(rows) == 0 {
		return storedReminderList{}, false, nil
	}
	return rows[0], true, nil
}

func readStoredReminderLists(ctx context.Context, runner sqlQueryExecutor, whereAndOrder string, args ...any) ([]storedReminderList, error) {
	query := `SELECT canonical_identifier, reference, external_identifier, cloudkit_identifier,
		title, color_hex, account_name, last_modified_unix,
		source_origin, contributing_source_origins, device_name, record
		FROM reminders_lists ` + whereAndOrder
	rows, err := runner.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []storedReminderList
	for rows.Next() {
		var item storedReminderList
		var canonicalRaw, originRaw, contributingRaw string
		var encoded []byte
		if err := rows.Scan(
			&canonicalRaw,
			&item.reference,
			&item.externalIdentifier,
			&item.cloudKitIdentifier,
			&item.title,
			&item.colorHex,
			&item.accountName,
			&item.lastModifiedUnix,
			&originRaw,
			&contributingRaw,
			&item.deviceName,
			&encoded,
		); err != nil {
			return nil, err
		}
		item.canonicalIdentifier = ReminderListCanonicalIdentifier(canonicalRaw)
		item.sourceOrigin = parseReminderSourceOrigin(originRaw)
		item.contributingSourceOrigins = parseContributingSourceOrigins(contributingRaw)
		rec := &contract.ReminderList{}
		if err := proto.Unmarshal(encoded, rec); err != nil {
			return nil, fmt.Errorf("decode reminder list %s: %w", item.reference, err)
		}
		item.record = rec
		out = append(out, item)
	}
	return out, rows.Err()
}

func readStoredReminderItemByCanonicalID(ctx context.Context, runner sqlQueryExecutor, canonicalID ReminderCanonicalIdentifier) (storedReminderItem, bool, error) {
	rows, err := readStoredReminderItems(ctx, runner, "WHERE canonical_identifier=?", string(canonicalID))
	if err != nil {
		return storedReminderItem{}, false, err
	}
	if len(rows) == 0 {
		return storedReminderItem{}, false, nil
	}
	return rows[0], true, nil
}

func readStoredReminderItems(ctx context.Context, runner sqlQueryExecutor, whereAndOrder string, args ...any) ([]storedReminderItem, error) {
	query := `SELECT canonical_identifier, reference, external_identifier, cloudkit_identifier,
		list_canonical_identifier, list_title, parent_canonical_identifier,
		title, notes, completed, completed_unix, created_unix, last_modified_unix,
		due_unix, all_day, time_zone, utc_offset_seconds,
		flagged, priority, url, start_unix,
		source_origin, contributing_source_origins, device_name, record
		FROM reminders_items ` + whereAndOrder
	rows, err := runner.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []storedReminderItem
	for rows.Next() {
		var item storedReminderItem
		var canonicalRaw, listCanonicalRaw, parentCanonicalRaw, originRaw, contributingRaw string
		var completedInt, allDayInt, flaggedInt int64
		var priorityInt int32
		var encoded []byte
		if err := rows.Scan(
			&canonicalRaw,
			&item.reference,
			&item.externalIdentifier,
			&item.cloudKitIdentifier,
			&listCanonicalRaw,
			&item.listTitle,
			&parentCanonicalRaw,
			&item.title,
			&item.notes,
			&completedInt,
			&item.completedUnix,
			&item.createdUnix,
			&item.lastModifiedUnix,
			&item.dueUnix,
			&allDayInt,
			&item.timeZone,
			&item.utcOffsetSeconds,
			&flaggedInt,
			&priorityInt,
			&item.url,
			&item.startUnix,
			&originRaw,
			&contributingRaw,
			&item.deviceName,
			&encoded,
		); err != nil {
			return nil, err
		}
		item.canonicalIdentifier = ReminderCanonicalIdentifier(canonicalRaw)
		item.listCanonicalIdentifier = ReminderListCanonicalIdentifier(listCanonicalRaw)
		item.parentCanonicalIdentifier = ReminderCanonicalIdentifier(parentCanonicalRaw)
		item.completed = completedInt != 0
		item.allDay = allDayInt != 0
		item.flagged = flaggedInt != 0
		item.priority = ReminderPriorityLevel(priorityInt)
		item.sourceOrigin = parseReminderSourceOrigin(originRaw)
		item.contributingSourceOrigins = parseContributingSourceOrigins(contributingRaw)
		rec := &contract.ReminderItem{}
		if err := proto.Unmarshal(encoded, rec); err != nil {
			return nil, fmt.Errorf("decode reminder %s: %w", item.reference, err)
		}
		item.record = rec
		out = append(out, item)
	}
	return out, rows.Err()
}

func recordRemindersUpdateCompletion(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(
		ctx,
		"INSERT INTO reminders_update_completion VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET completed_time=excluded.completed_time",
		prototext.Format(timestamppb.Now()),
	)
	return err
}

func recordAppliedRemindersImport(
	ctx context.Context,
	runner sqlQueryExecutor,
	batchName string,
	origin contract.ReminderSourceOrigin,
	deviceName string,
	stats remindersUpdateStatistics,
) error {
	_, err := runner.ExecContext(ctx, `
		INSERT INTO reminders_imports(batch_name, source_origin, device_name, imported_at, records_added, records_updated, records_removed)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(batch_name) DO UPDATE SET
			source_origin=excluded.source_origin,
			device_name=excluded.device_name,
			imported_at=excluded.imported_at,
			records_added=excluded.records_added,
			records_updated=excluded.records_updated,
			records_removed=excluded.records_removed`,
		batchName,
		origin.String(),
		strings.TrimSpace(deviceName),
		time.Now().UTC().Format(time.RFC3339),
		int64(stats.remindersAdded+stats.listsAdded),
		int64(stats.remindersUpdated+stats.listsUpdated),
		int64(stats.remindersRemoved),
	)
	return err
}

func remindersImportWasApplied(ctx context.Context, runner sqlQueryExecutor, batchName string) (bool, error) {
	var applied int
	err := runner.QueryRowContext(ctx, "SELECT 1 FROM reminders_imports WHERE batch_name=?", batchName).Scan(&applied)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func boolToSQLiteInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}
