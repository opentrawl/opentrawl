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

const remindersArchiveSchema = `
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

func reminderListAccountTitleAliasKey(normalizedAccount, normalizedTitle string) string {
	if normalizedAccount == "" || normalizedTitle == "" {
		return ""
	}
	return "list:account-title:" + normalizedAccount + "\x00" + normalizedTitle
}

func resolveReminderListTitleAlias(
	ctx context.Context,
	runner sqlQueryExecutor,
	normalizedAccount string,
	normalizedTitle string,
) (ReminderListCanonicalIdentifier, bool, error) {
	if normalizedTitle == "" {
		return "", false, nil
	}
	if accountTitleKey := reminderListAccountTitleAliasKey(normalizedAccount, normalizedTitle); accountTitleKey != "" {
		if target, ok, err := resolveAliasCanonicalIdentifier(ctx, runner, accountTitleKey); err != nil {
			return "", false, err
		} else if ok {
			return ReminderListCanonicalIdentifier(target), true, nil
		}
	}
	target, ok, err := resolveAliasCanonicalIdentifier(ctx, runner, "list:title:"+normalizedTitle)
	if err != nil || !ok {
		return "", false, err
	}
	candidate, exists, err := readStoredReminderListByCanonicalID(ctx, runner, ReminderListCanonicalIdentifier(target))
	if err != nil || !exists {
		return "", false, err
	}
	candidateAccount := normalizeReminderLookupIdentifier(candidate.accountName)
	if normalizedAccount != "" && candidateAccount != "" && normalizedAccount != candidateAccount {
		return "", false, nil
	}
	return candidate.canonicalIdentifier, true, nil
}

func recordReminderListTitleAliases(
	ctx context.Context,
	runner sqlQueryExecutor,
	canonicalID ReminderListCanonicalIdentifier,
	normalizedAccount string,
	normalizedTitle string,
) error {
	if normalizedTitle == "" {
		return nil
	}
	if accountTitleKey := reminderListAccountTitleAliasKey(normalizedAccount, normalizedTitle); accountTitleKey != "" {
		if err := upsertIdentifierAliases(ctx, runner, string(canonicalID), accountTitleKey); err != nil {
			return err
		}
	}
	titleAliasKey := "list:title:" + normalizedTitle
	existingTarget, found, err := resolveAliasCanonicalIdentifier(ctx, runner, titleAliasKey)
	if err != nil {
		return err
	}
	if !found || ReminderListCanonicalIdentifier(existingTarget) == canonicalID {
		return upsertIdentifierAliases(ctx, runner, string(canonicalID), titleAliasKey)
	}
	// Preserve an existing title alias owned by another live list in a different
	// account so two accounts with the same list name do not overwrite each other.
	_, existingStillLive, err := readStoredReminderListByCanonicalID(ctx, runner, ReminderListCanonicalIdentifier(existingTarget))
	if err != nil {
		return err
	}
	if !existingStillLive {
		return upsertIdentifierAliases(ctx, runner, string(canonicalID), titleAliasKey)
	}
	return nil
}

func resolveAliasCanonicalIdentifier(ctx context.Context, runner sqlQueryExecutor, aliasKeys ...string) (string, bool, error) {
	for _, aliasKey := range aliasKeys {
		if aliasKey == "" {
			continue
		}
		var target string
		err := runner.QueryRowContext(ctx, "SELECT canonical_identifier FROM reminders_identifier_aliases WHERE alias_key=?", aliasKey).Scan(&target)
		if err == nil && target != "" {
			return target, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}
	return "", false, nil
}

func upsertIdentifierAliases(ctx context.Context, runner sqlQueryExecutor, target string, aliasKeys ...string) error {
	seen := make(map[string]struct{}, len(aliasKeys))
	for _, aliasKey := range aliasKeys {
		if aliasKey == "" {
			continue
		}
		if _, dup := seen[aliasKey]; dup {
			continue
		}
		seen[aliasKey] = struct{}{}
		if _, err := runner.ExecContext(
			ctx,
			"INSERT INTO reminders_identifier_aliases(alias_key, canonical_identifier) VALUES(?,?) ON CONFLICT(alias_key) DO UPDATE SET canonical_identifier=excluded.canonical_identifier",
			aliasKey,
			target,
		); err != nil {
			return err
		}
	}
	return nil
}

func upsertDeduplicatedReminderList(
	ctx context.Context,
	runner sqlQueryExecutor,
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

	normExt := normalizeReminderLookupIdentifier(cloned.GetExternalIdentifier())
	normCK := normalizeReminderLookupIdentifier(cloned.GetCloudkitIdentifier())
	normTitle := normalizeReminderLookupIdentifier(cloned.GetTitle())
	normAccount := normalizeReminderLookupIdentifier(cloned.GetAccountName())

	var idLookupKeys []string
	var incomingIDAliases []string
	if normExt != "" {
		idLookupKeys = append(idLookupKeys, "list:ext:"+normExt, "list:ck:"+normExt)
		incomingIDAliases = append(incomingIDAliases, "list:ext:"+normExt)
	}
	if normCK != "" {
		idLookupKeys = append(idLookupKeys, "list:ck:"+normCK, "list:ext:"+normCK)
		incomingIDAliases = append(incomingIDAliases, "list:ck:"+normCK)
	}

	resolvedTarget, foundAlias, err := resolveAliasCanonicalIdentifier(ctx, runner, idLookupKeys...)
	if err != nil {
		return "", false, false, err
	}
	if foundAlias {
		canonicalID = ReminderListCanonicalIdentifier(resolvedTarget)
	} else if titleTarget, foundByTitle, titleErr := resolveReminderListTitleAlias(ctx, runner, normAccount, normTitle); titleErr != nil {
		return "", false, false, titleErr
	} else if foundByTitle {
		canonicalID = titleTarget
	} else {
		canonicalID = computeReminderListCanonicalIdentifier(cloned)
	}

	existing, exists, err := readStoredReminderListByCanonicalID(ctx, runner, canonicalID)
	if err != nil {
		return "", false, false, err
	}

	incomingLastMod := timestampUnixSeconds(cloned.GetLastModifiedAt())
	mergedRecord := cloned
	mergedDevice := strings.TrimSpace(deviceName)
	contributingOrigins := mergeContributingSourceOrigins(nil, origin)

	if exists {
		contributingOrigins = mergeContributingSourceOrigins(existing.contributingSourceOrigins, origin)
		mergedRecord = mergeReminderListRecords(existing.record, cloned, existing.lastModifiedUnix, incomingLastMod)
		if mergedDevice == "" || (existing.lastModifiedUnix > incomingLastMod && existing.deviceName != "") {
			mergedDevice = existing.deviceName
		}
		if proto.Equal(existing.record, mergedRecord) &&
			mergeContributingSourceOrigins(existing.contributingSourceOrigins, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED) == contributingOrigins &&
			existing.deviceName == mergedDevice {
			if err := upsertIdentifierAliases(ctx, runner, string(canonicalID), incomingIDAliases...); err != nil {
				return "", false, false, err
			}
			if err := recordReminderListTitleAliases(ctx, runner, canonicalID, normAccount, normTitle); err != nil {
				return "", false, false, err
			}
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

	allIDAliases := append([]string(nil), incomingIDAliases...)
	if ext := normalizeReminderLookupIdentifier(mergedRecord.GetExternalIdentifier()); ext != "" {
		allIDAliases = append(allIDAliases, "list:ext:"+ext)
	}
	if ck := normalizeReminderLookupIdentifier(mergedRecord.GetCloudkitIdentifier()); ck != "" {
		allIDAliases = append(allIDAliases, "list:ck:"+ck)
	}
	if err := upsertIdentifierAliases(ctx, runner, string(canonicalID), allIDAliases...); err != nil {
		return "", false, false, err
	}
	if err := recordReminderListTitleAliases(ctx, runner, canonicalID, normAccount, normTitle); err != nil {
		return "", false, false, err
	}
	mergedAccount := normalizeReminderLookupIdentifier(mergedRecord.GetAccountName())
	mergedTitle := normalizeReminderLookupIdentifier(mergedRecord.GetTitle())
	if err := recordReminderListTitleAliases(ctx, runner, canonicalID, mergedAccount, mergedTitle); err != nil {
		return "", false, false, err
	}
	return canonicalID, added, updated, nil
}

func mergeReminderListRecords(existing, incoming *contract.ReminderList, existingMod, incomingMod int64) *contract.ReminderList {
	winner := proto.Clone(existing).(*contract.ReminderList)
	loser := incoming
	if incomingMod > existingMod || (incomingMod == existingMod && existing.GetTitle() == "" && incoming.GetTitle() != "") {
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
	runner sqlQueryExecutor,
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

	// Resolve canonical list identifier first so content-hash deduplication
	// scopes reminders by canonical list across Mac and iPhone sources.
	listCanonicalID := ReminderListCanonicalIdentifier("")
	rawListID := normalizeReminderLookupIdentifier(cloned.GetListExternalIdentifier())
	normListTitle := normalizeReminderLookupIdentifier(cloned.GetListTitle())
	if rawListID != "" {
		if target, ok, err := resolveAliasCanonicalIdentifier(ctx, runner, "list:ext:"+rawListID, "list:ck:"+rawListID); err != nil {
			return "", false, false, err
		} else if ok {
			listCanonicalID = ReminderListCanonicalIdentifier(target)
		}
	}
	if listCanonicalID == "" && normListTitle != "" {
		if target, ok, err := resolveAliasCanonicalIdentifier(ctx, runner, "list:title:"+normListTitle); err != nil {
			return "", false, false, err
		} else if ok {
			listCanonicalID = ReminderListCanonicalIdentifier(target)
		}
	}
	if listCanonicalID == "" && rawListID != "" {
		listCanonicalID = ReminderListCanonicalIdentifier(rawListID)
	}
	if listCanonicalID != "" && cloned.GetListTitle() == "" {
		if listRow, ok, err := readStoredReminderListByCanonicalID(ctx, runner, listCanonicalID); err == nil && ok {
			cloned.ListTitle = listRow.title
		}
	}

	normExt := normalizeReminderLookupIdentifier(cloned.GetExternalIdentifier())
	normCK := normalizeReminderLookupIdentifier(cloned.GetCloudkitIdentifier())
	contentHash := computeReminderItemContentHash(listCanonicalID, cloned)

	var explicitLookupKeys []string
	var incomingAliases []string
	if normExt != "" {
		explicitLookupKeys = append(explicitLookupKeys, "rem:ext:"+normExt, "rem:ck:"+normExt)
		incomingAliases = append(incomingAliases, "rem:ext:"+normExt)
	}
	if normCK != "" {
		explicitLookupKeys = append(explicitLookupKeys, "rem:ck:"+normCK, "rem:ext:"+normCK)
		incomingAliases = append(incomingAliases, "rem:ck:"+normCK)
	}
	incomingAliases = append(incomingAliases, "rem:hash:"+contentHash)

	resolvedTarget, foundAlias, err := resolveAliasCanonicalIdentifier(ctx, runner, explicitLookupKeys...)
	if err != nil {
		return "", false, false, err
	}
	if !foundAlias {
		resolvedTarget, foundAlias, err = resolveAliasCanonicalIdentifier(ctx, runner, "rem:hash:"+contentHash)
		if err != nil {
			return "", false, false, err
		}
	}
	if foundAlias {
		canonicalID = ReminderCanonicalIdentifier(resolvedTarget)
	} else {
		canonicalID = computeReminderItemCanonicalIdentifier(listCanonicalID, cloned)
	}

	parentCanonicalID := ReminderCanonicalIdentifier("")
	if rawParentID := normalizeReminderLookupIdentifier(cloned.GetParentReminderExternalIdentifier()); rawParentID != "" {
		if target, ok, err := resolveAliasCanonicalIdentifier(ctx, runner, "rem:ext:"+rawParentID, "rem:ck:"+rawParentID); err != nil {
			return "", false, false, err
		} else if ok {
			parentCanonicalID = ReminderCanonicalIdentifier(target)
		} else {
			parentCanonicalID = ReminderCanonicalIdentifier(rawParentID)
		}
	}

	existing, exists, err := readStoredReminderItemByCanonicalID(ctx, runner, canonicalID)
	if err != nil {
		return "", false, false, err
	}

	incomingLastMod := timestampUnixSeconds(cloned.GetLastModifiedAt())
	mergedRecord := cloned
	mergedListCanonicalID := listCanonicalID
	mergedParentCanonicalID := parentCanonicalID
	mergedDevice := strings.TrimSpace(deviceName)
	contributingOrigins := mergeContributingSourceOrigins(nil, origin)

	if exists {
		contributingOrigins = mergeContributingSourceOrigins(existing.contributingSourceOrigins, origin)
		mergedRecord = mergeReminderItemRecords(existing.record, cloned, existing.lastModifiedUnix, incomingLastMod)
		if mergedListCanonicalID == "" || (existing.lastModifiedUnix > incomingLastMod && existing.listCanonicalIdentifier != "") {
			mergedListCanonicalID = existing.listCanonicalIdentifier
		}
		if mergedParentCanonicalID == "" || (existing.lastModifiedUnix > incomingLastMod && existing.parentCanonicalIdentifier != "") {
			mergedParentCanonicalID = existing.parentCanonicalIdentifier
		}
		if mergedDevice == "" || (existing.lastModifiedUnix > incomingLastMod && existing.deviceName != "") {
			mergedDevice = existing.deviceName
		}
		if proto.Equal(existing.record, mergedRecord) &&
			existing.listCanonicalIdentifier == mergedListCanonicalID &&
			existing.parentCanonicalIdentifier == mergedParentCanonicalID &&
			mergeContributingSourceOrigins(existing.contributingSourceOrigins, contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED) == contributingOrigins &&
			existing.deviceName == mergedDevice {
			if err := upsertIdentifierAliases(ctx, runner, string(canonicalID), incomingAliases...); err != nil {
				return "", false, false, err
			}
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

	if err := refreshReminderFTSRow(ctx, runner, ref, mergedRecord, contributingOrigins); err != nil {
		return "", false, false, err
	}

	allAliases := append([]string(nil), incomingAliases...)
	if ext := normalizeReminderLookupIdentifier(mergedRecord.GetExternalIdentifier()); ext != "" {
		allAliases = append(allAliases, "rem:ext:"+ext)
	}
	if ck := normalizeReminderLookupIdentifier(mergedRecord.GetCloudkitIdentifier()); ck != "" {
		allAliases = append(allAliases, "rem:ck:"+ck)
	}
	allAliases = append(allAliases, "rem:hash:"+computeReminderItemContentHash(mergedListCanonicalID, mergedRecord))
	if err := upsertIdentifierAliases(ctx, runner, string(canonicalID), allAliases...); err != nil {
		return "", false, false, err
	}
	return canonicalID, added, updated, nil
}

func mergeReminderItemRecords(existing, incoming *contract.ReminderItem, existingMod, incomingMod int64) *contract.ReminderItem {
	winner := proto.Clone(existing).(*contract.ReminderItem)
	loser := incoming
	if incomingMod > existingMod {
		winner = proto.Clone(incoming).(*contract.ReminderItem)
		loser = existing
	}
	// iOS EventKit never exposes isFlagged, so an EventKit observation must not
	// clear a flagged bit observed from macOS Reminders SQLite.
	if incoming.GetSourceOrigin() == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT ||
		winner.GetSourceOrigin() == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_IOS_EVENTKIT {
		winner.Flagged = existing.GetFlagged() || incoming.GetFlagged()
	}
	// Backfill immutable identifiers and any fields missing on the winning side.
	if winner.GetExternalIdentifier() == "" {
		winner.ExternalIdentifier = loser.GetExternalIdentifier()
	}
	if winner.GetCloudkitIdentifier() == "" {
		winner.CloudkitIdentifier = loser.GetCloudkitIdentifier()
	}
	if winner.GetListExternalIdentifier() == "" {
		winner.ListExternalIdentifier = loser.GetListExternalIdentifier()
	}
	if winner.GetListTitle() == "" {
		winner.ListTitle = loser.GetListTitle()
	}
	if winner.GetParentReminderExternalIdentifier() == "" {
		winner.ParentReminderExternalIdentifier = loser.GetParentReminderExternalIdentifier()
	}
	if winner.GetTitle() == "" {
		winner.Title = loser.GetTitle()
	}
	if winner.GetNotes() == "" && incomingMod == existingMod {
		winner.Notes = loser.GetNotes()
	}
	if winner.GetCreatedAt() == nil {
		winner.CreatedAt = loser.GetCreatedAt()
	}
	if winner.GetLastModifiedAt() == nil {
		winner.LastModifiedAt = loser.GetLastModifiedAt()
	}
	if winner.GetTimeZone() == "" {
		winner.TimeZone = loser.GetTimeZone()
	}
	if winner.GetUtcOffsetSeconds() == 0 {
		winner.UtcOffsetSeconds = loser.GetUtcOffsetSeconds()
	}
	if winner.GetUrl() == "" && incomingMod == existingMod {
		winner.Url = loser.GetUrl()
	}
	if winner.GetStartAt() == nil && incomingMod == existingMod {
		winner.StartAt = loser.GetStartAt()
	}
	if winner.GetSourceOrigin() == contract.ReminderSourceOrigin_REMINDER_SOURCE_ORIGIN_UNSPECIFIED {
		winner.SourceOrigin = loser.GetSourceOrigin()
	}
	return winner
}

func deleteReminderByIdentifier(ctx context.Context, runner sqlQueryExecutor, rawIdentifier string) (bool, error) {
	norm := normalizeReminderLookupIdentifier(rawIdentifier)
	if norm == "" {
		return false, nil
	}
	canonicalID := ReminderCanonicalIdentifier(norm)
	if target, ok, err := resolveAliasCanonicalIdentifier(ctx, runner, "rem:ext:"+norm, "rem:ck:"+norm); err != nil {
		return false, err
	} else if ok {
		canonicalID = ReminderCanonicalIdentifier(target)
	}
	return deleteReminderByCanonicalID(ctx, runner, canonicalID)
}

func deleteReminderByCanonicalID(ctx context.Context, runner sqlQueryExecutor, canonicalID ReminderCanonicalIdentifier) (bool, error) {
	ref := canonicalReminderReference(canonicalID)
	res, err := runner.ExecContext(ctx, "DELETE FROM reminders_items WHERE canonical_identifier=?", string(canonicalID))
	if err != nil {
		return false, err
	}
	affected, _ := res.RowsAffected()
	if _, err := runner.ExecContext(ctx, "DELETE FROM reminders_search WHERE reference=?", ref); err != nil {
		return false, err
	}
	if _, err := runner.ExecContext(ctx, "DELETE FROM reminders_identifier_aliases WHERE canonical_identifier=?", string(canonicalID)); err != nil {
		return false, err
	}
	return affected > 0, nil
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

func remindersArchiveCursor(ctx context.Context, db *sql.DB) (string, error) {
	var listCount, itemCount, importCount int64
	var maxItemMod int64
	var completedTime string
	if err := db.QueryRowContext(ctx, `
		SELECT
			(SELECT count(*) FROM reminders_lists),
			(SELECT count(*) FROM reminders_items),
			(SELECT count(*) FROM reminders_imports),
			COALESCE((SELECT max(last_modified_unix) FROM reminders_items), 0),
			COALESCE((SELECT completed_time FROM reminders_update_completion WHERE singleton=1), '')`).Scan(
		&listCount, &itemCount, &importCount, &maxItemMod, &completedTime,
	); err != nil {
		return "", fmt.Errorf("read reminders archive cursor: %w", err)
	}
	digest := deterministicReminderContentHash(completedTime)
	return fmt.Sprintf("reminders:l%d:r%d:i%d:m%d:%s", listCount, itemCount, importCount, maxItemMod, digest[:8]), nil
}

func boolToSQLiteInt(value bool) int64 {
	if value {
		return 1
	}
	return 0
}
