package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/contacts/internal/model"
	"github.com/opentrawl/opentrawl/trawlkit/state"
)

const (
	contactsArchiveUpdateMarkerEntityType                            = "archive_update"
	lastSuccessfullyCompletedContactsArchiveUpdateTimeMarkerIdentity = "last_successfully_completed_archive_update_time"
)

// SnapshotStats describes changes to source-owned contact records. People are
// stable groupings of those records, so a newly seen source contact can join an
// existing person without creating a second person.
type SnapshotStats struct {
	Added   int
	Updated int
	Removed int
}

type sourceContactRow struct {
	Source    string
	SourceID  string
	PersonID  string
	Contact   model.SourceContact
	UpdatedAt time.Time
}

// UpdateContactSnapshot replaces one source's current contact snapshot. The
// source-contact-to-person link is stored independently, making grouping
// reversible while keeping source facts replaceable on later updates.
func (s *Store) UpdateContactSnapshot(ctx context.Context, source string, contacts []model.SourceContact, now time.Time) (SnapshotStats, error) {
	var stats SnapshotStats
	err := s.withTransaction(ctx, func(scoped *Store) error {
		var err error
		stats, err = scoped.updateContactSnapshot(ctx, source, contacts, now)
		if err != nil {
			return err
		}
		if err := state.New(scoped.database()).Set(
			ctx,
			AppID,
			contactsArchiveUpdateMarkerEntityType,
			lastSuccessfullyCompletedContactsArchiveUpdateTimeMarkerIdentity,
			now.UTC().Format(time.RFC3339Nano),
		); err != nil {
			return err
		}
		return nil
	})
	return stats, err
}

func (s *Store) updateContactSnapshot(ctx context.Context, source string, contacts []model.SourceContact, now time.Time) (SnapshotStats, error) {
	source = strings.ToLower(strings.TrimSpace(source))
	if source == "" {
		return SnapshotStats{}, fmt.Errorf("contact source is required")
	}
	now = now.UTC()
	existing, err := s.sourceContacts(ctx, source)
	if err != nil {
		return SnapshotStats{}, err
	}
	people, err := s.People(ctx)
	if err != nil {
		return SnapshotStats{}, err
	}
	cleaned := cleanNamedSourceContacts(source, contacts)
	policy, err := s.snapshotMatchPolicy(ctx, source, cleaned)
	if err != nil {
		return SnapshotStats{}, err
	}
	byID := make(map[string]sourceContactRow, len(existing))
	for _, row := range existing {
		byID[row.SourceID] = row
	}
	seen := make(map[string]bool, len(contacts))
	affected := map[string]bool{}
	pendingAvatars := map[string]*model.SourceAvatar{}
	stats := SnapshotStats{}
	for _, contact := range cleaned {
		sourceID := sourceContactID(contact)
		if seen[sourceID] {
			continue
		}
		seen[sourceID] = true
		var err error
		people, err = s.upsertSnapshotSourceContact(ctx, source, sourceID, contact, byID, people, policy, now, affected, pendingAvatars, &stats)
		if err != nil {
			return SnapshotStats{}, err
		}
	}
	if err := s.removeUnseenSourceContacts(ctx, source, existing, seen, affected, &stats); err != nil {
		return SnapshotStats{}, err
	}
	repaired, err := s.repairHistoricalHouseholdGroups(ctx, source, policy, now)
	if err != nil {
		return SnapshotStats{}, err
	}
	for personID := range repaired {
		affected[personID] = true
	}
	for personID := range affected {
		managedSources := repaired[personID]
		if managedSources == nil {
			managedSources = map[string]bool{source: true}
		}
		if err := s.rebuildPersonFromSourceSet(ctx, personID, managedSources, pendingAvatars, now); err != nil {
			return SnapshotStats{}, err
		}
	}
	return stats, nil
}

func cleanNamedSourceContacts(source string, contacts []model.SourceContact) []model.SourceContact {
	cleaned := make([]model.SourceContact, 0, len(contacts))
	for _, incoming := range contacts {
		contact := cleanSourceContact(source, incoming)
		if contact.Name != "" {
			cleaned = append(cleaned, contact)
		}
	}
	return cleaned
}

func (s *Store) upsertSnapshotSourceContact(
	ctx context.Context,
	source string,
	sourceID string,
	contact model.SourceContact,
	byID map[string]sourceContactRow,
	people []model.Person,
	policy contactMatchPolicy,
	now time.Time,
	affected map[string]bool,
	pendingAvatars map[string]*model.SourceAvatar,
	stats *SnapshotStats,
) ([]model.Person, error) {
	row, found := byID[sourceID]
	previousPersonID := row.PersonID
	changed := false
	if !found {
		var err error
		row.PersonID, people, err = s.assignPersonForNewSourceContact(ctx, people, contact, policy, now)
		if err != nil {
			return people, err
		}
		stats.Added++
		changed = true
	} else if !sameSourceContact(row.Contact, contact) {
		stats.Updated++
		changed = true
	}
	row.Source = source
	row.SourceID = sourceID
	row.Contact = contact
	row.UpdatedAt = now
	if found {
		if err := s.reconcileExistingSourceContactGrouping(ctx, &row, previousPersonID, policy, affected); err != nil {
			return people, err
		}
	}
	if contact.Avatar != nil && len(contact.Avatar.Data) > 0 {
		pendingAvatars[sourceContactKey(source, sourceID)] = contact.Avatar
	}
	if err := s.saveSourceContact(ctx, row); err != nil {
		return people, err
	}
	if changed {
		affected[row.PersonID] = true
	}
	return people, nil
}

func (s *Store) assignPersonForNewSourceContact(
	ctx context.Context,
	people []model.Person,
	contact model.SourceContact,
	policy contactMatchPolicy,
	now time.Time,
) (string, []model.Person, error) {
	idx := matchContact(people, contact, policy)
	if idx < 0 {
		person := personFromSourceContact(contact, now)
		if err := s.SavePerson(ctx, person); err != nil {
			return "", people, err
		}
		return person.ID, append(people, person), nil
	}
	people[idx] = addSourceContactProjection(people[idx], contact, now)
	return people[idx].ID, people, nil
}

func (s *Store) reconcileExistingSourceContactGrouping(
	ctx context.Context,
	row *sourceContactRow,
	previousPersonID string,
	policy contactMatchPolicy,
	affected map[string]bool,
) error {
	hasGroupingOverride, err := s.sourceContactHasGroupingOverride(ctx, row.Source, row.SourceID)
	if err != nil || hasGroupingOverride {
		return err
	}
	matchingPersonID, matchedExactlyOneOtherPerson, err := s.personWithUniqueStrongIdentityMatchForSourceContact(ctx, *row, policy)
	if err != nil || !matchedExactlyOneOtherPerson {
		return err
	}
	row.PersonID = matchingPersonID
	affected[previousPersonID] = true
	affected[matchingPersonID] = true
	return nil
}

func (s *Store) removeUnseenSourceContacts(
	ctx context.Context,
	source string,
	existing []sourceContactRow,
	seen map[string]bool,
	affected map[string]bool,
	stats *SnapshotStats,
) error {
	for _, row := range existing {
		if seen[row.SourceID] {
			continue
		}
		if _, err := s.database().ExecContext(ctx, `delete from source_contact_group_overrides where source = ? and source_id = ?`, source, row.SourceID); err != nil {
			return err
		}
		if _, err := s.database().ExecContext(ctx, `delete from source_contacts where source = ? and source_id = ?`, source, row.SourceID); err != nil {
			return err
		}
		stats.Removed++
		affected[row.PersonID] = true
	}
	return nil
}

func (s *Store) sourceContactHasGroupingOverride(
	ctx context.Context,
	source string,
	sourceID string,
) (bool, error) {
	var overrideCount int
	err := s.database().QueryRowContext(
		ctx,
		`select count(*) from source_contact_group_overrides where source = ? and source_id = ?`,
		source,
		sourceID,
	).Scan(&overrideCount)
	return overrideCount > 0, err
}

// personWithUniqueStrongIdentityMatchForSourceContact finds the one other
// Person this source contact belongs to. Several People that all share the
// same single identifier with it are one identity seen from several sources;
// People matched through different identifiers stay apart. A source contact
// moves only to a Person with more source contacts, so repeated updates settle.
func (s *Store) personWithUniqueStrongIdentityMatchForSourceContact(
	ctx context.Context,
	currentSourceContact sourceContactRow,
	policy contactMatchPolicy,
) (string, bool, error) {
	allSourceContacts, err := s.allSourceContacts(ctx)
	if err != nil {
		return "", false, err
	}
	sourceContactCountByPerson := map[string]int{}
	matchingPersonIdentifiers := map[string]struct{}{}
	matchingIdentityKeys := map[string]struct{}{}
	for _, otherSourceContact := range allSourceContacts {
		sourceContactCountByPerson[otherSourceContact.PersonID]++
		if otherSourceContact.PersonID == currentSourceContact.PersonID {
			continue
		}
		for _, key := range sharedIdentityKeys(currentSourceContact.Contact, otherSourceContact.Contact, policy) {
			matchingPersonIdentifiers[otherSourceContact.PersonID] = struct{}{}
			matchingIdentityKeys[key] = struct{}{}
		}
	}
	if len(matchingPersonIdentifiers) == 0 || (len(matchingPersonIdentifiers) > 1 && len(matchingIdentityKeys) > 1) {
		return "", false, nil
	}
	largestPersonIdentifier := currentSourceContact.PersonID
	for personIdentifier := range matchingPersonIdentifiers {
		count, largestCount := sourceContactCountByPerson[personIdentifier], sourceContactCountByPerson[largestPersonIdentifier]
		if count > largestCount || (count == largestCount && personIdentifier < largestPersonIdentifier) {
			largestPersonIdentifier = personIdentifier
		}
	}
	return largestPersonIdentifier, largestPersonIdentifier != currentSourceContact.PersonID, nil
}

func (s *Store) snapshotMatchPolicy(ctx context.Context, source string, incoming []model.SourceContact) (contactMatchPolicy, error) {
	rows, err := s.allSourceContacts(ctx)
	if err != nil {
		return contactMatchPolicy{}, err
	}
	contactsBySource := map[string][]model.SourceContact{source: incoming}
	for _, row := range rows {
		if row.Source == source {
			continue
		}
		contactsBySource[row.Source] = append(contactsBySource[row.Source], row.Contact)
	}
	return contactMatchPolicyForContacts(contactsBySource), nil
}

func contactMatchPolicyForContacts(contactsBySource map[string][]model.SourceContact) contactMatchPolicy {
	policy := contactMatchPolicy{internationalPhoneByNationalPhone: internationalPhonesByNationalPhone(contactsBySource)}
	ambiguous := map[string]bool{}
	for _, addressBookSource := range []string{"apple", "google"} {
		counts := map[string]int{}
		for _, contact := range contactsBySource[addressBookSource] {
			for key := range sourceContactIdentityKeys(contact, policy) {
				counts[key]++
			}
		}
		for key, count := range counts {
			if count > 1 {
				ambiguous[key] = true
			}
		}
	}
	policy.ambiguousIdentityKeys = ambiguous
	return policy
}

func internationalPhonesByNationalPhone(contactsBySource map[string][]model.SourceContact) map[string]string {
	archivedPhones := map[string]bool{}
	for _, contacts := range contactsBySource {
		for _, contact := range contacts {
			for _, phone := range contact.Phones {
				archivedPhones[model.NormalizePhone(phone.Value)] = true
			}
		}
	}
	internationalPhones := map[string]string{}
	for phone := range archivedPhones {
		var matches []string
		for _, candidate := range model.InternationalPhonesForNationalPhone(phone) {
			if archivedPhones[candidate] {
				matches = append(matches, candidate)
			}
		}
		if len(matches) == 1 {
			internationalPhones[phone] = matches[0]
		}
	}
	return internationalPhones
}

func sourceContactIdentityKeys(contact model.SourceContact, policy contactMatchPolicy) map[string]bool {
	keys := map[string]bool{}
	for _, value := range contact.Emails {
		if key := emailIdentityKey(value.Value); key != "" {
			keys[key] = true
		}
	}
	for _, value := range contact.Phones {
		if key := policy.phoneIdentityKey(value.Value); key != "" {
			keys[key] = true
		}
	}
	for service, values := range contact.Accounts {
		for _, value := range values {
			if key := accountIdentityKey(service, value); key != "" {
				keys[key] = true
			}
		}
	}
	return keys
}

// repairHistoricalHouseholdGroups repairs the one unsafe grouping produced by
// the pre-snapshot importer: two different records from one source joined only
// because they shared a household identifier. It runs only when that source
// supplies a complete replacement snapshot. It is deliberately not a global
// graph recomputation: accepted links survive mutable facts, explicit moves
// win, and exact-name matches cannot form transitive bridges across People.
func (s *Store) repairHistoricalHouseholdGroups(ctx context.Context, source string, policy contactMatchPolicy, now time.Time) (map[string]map[string]bool, error) {
	rows, err := s.allSourceContacts(ctx)
	if err != nil || len(rows) == 0 {
		return map[string]map[string]bool{}, err
	}
	byPerson := map[string][]sourceContactRow{}
	for _, row := range rows {
		byPerson[row.PersonID] = append(byPerson[row.PersonID], row)
	}
	affected := map[string]map[string]bool{}
	for personID, grouped := range byPerson {
		anchors := sourceRows(grouped, source)
		if len(anchors) < 2 || !personGroupingNeedsRepair(anchors, policy) {
			continue
		}
		overridden, err := s.groupHasOverride(ctx, anchors)
		if err != nil {
			return nil, err
		}
		if overridden {
			continue
		}
		person, err := s.Person(ctx, personID)
		if err != nil {
			return nil, err
		}
		anchorGroups := householdAnchorGroups(anchors, policy)
		keeper := householdRepairKeeper(person, anchorGroups)
		components := make([][]sourceContactRow, len(anchorGroups))
		for index, group := range anchorGroups {
			components[index] = append(components[index], group...)
		}
		for _, row := range grouped {
			if row.Source == source {
				continue
			}
			matches := []int{}
			for index, group := range anchorGroups {
				if sourceContactMatchesGroup(row.Contact, group, policy) {
					matches = append(matches, index)
				}
			}
			if len(matches) == 1 {
				components[matches[0]] = append(components[matches[0]], row)
			} else {
				// Ambiguous evidence stays with the existing Person. It cannot
				// bridge the newly separated source records back together.
				components[keeper] = append(components[keeper], row)
			}
		}
		managed := map[string]bool{}
		for _, row := range grouped {
			managed[row.Source] = true
		}
		affected[personID] = copyStringSet(managed)
		for index, component := range components {
			if index == keeper {
				continue
			}
			created := personFromSourceContact(anchorGroups[index][0].Contact, now)
			if err := s.SavePerson(ctx, created); err != nil {
				return nil, err
			}
			affected[created.ID] = copyStringSet(managed)
			for _, row := range component {
				if _, err := s.database().ExecContext(ctx, `update source_contacts set person_id = ? where source = ? and source_id = ?`, created.ID, row.Source, row.SourceID); err != nil {
					return nil, err
				}
			}
		}
	}
	return affected, nil
}

func sourceRows(rows []sourceContactRow, source string) []sourceContactRow {
	out := []sourceContactRow{}
	for _, row := range rows {
		if row.Source == source {
			out = append(out, row)
		}
	}
	return out
}

func personGroupingNeedsRepair(rows []sourceContactRow, policy contactMatchPolicy) bool {
	for i, left := range rows {
		leftKeys := sourceContactIdentityKeys(left.Contact, policy)
		for _, right := range rows[i+1:] {
			sharesAmbiguousKey := false
			for key := range sourceContactIdentityKeys(right.Contact, policy) {
				if leftKeys[key] && policy.ambiguousIdentityKeys[key] {
					sharesAmbiguousKey = true
					break
				}
			}
			if !sharesAmbiguousKey {
				continue
			}
			leftPerson := personFromSourceContact(left.Contact, left.UpdatedAt)
			if model.NormalizeName(left.Contact.Name) != model.NormalizeName(right.Contact.Name) ||
				strongIdentifiersContradict(leftPerson, right.Contact, policy) {
				return true
			}
		}
	}
	return false
}

func (s *Store) groupHasOverride(ctx context.Context, rows []sourceContactRow) (bool, error) {
	for _, row := range rows {
		var count int
		if err := s.database().QueryRowContext(ctx, `select count(*) from source_contact_group_overrides where source = ? and source_id = ?`, row.Source, row.SourceID).Scan(&count); err != nil {
			return false, err
		}
		if count > 0 {
			return true, nil
		}
	}
	return false, nil
}

// householdAnchorGroups keeps legitimate duplicate cards together without
// introducing transitive identity edges. A card may join a group only when it
// matches every existing member, so a sparse same-name card cannot bridge two
// records whose strong identifiers contradict each other.
func householdAnchorGroups(anchors []sourceContactRow, policy contactMatchPolicy) [][]sourceContactRow {
	groups := [][]sourceContactRow{}
	for _, anchor := range anchors {
		placed := false
		for index, group := range groups {
			if sourceContactMatchesGroup(anchor.Contact, group, policy) {
				groups[index] = append(groups[index], anchor)
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, []sourceContactRow{anchor})
		}
	}
	return groups
}

func sourceContactMatchesGroup(contact model.SourceContact, group []sourceContactRow, policy contactMatchPolicy) bool {
	for _, member := range group {
		if !sourceContactsMatch(member.Contact, contact, policy) {
			return false
		}
	}
	return len(group) > 0
}

func householdRepairKeeper(person model.Person, groups [][]sourceContactRow) int {
	name := model.NormalizeName(person.Name)
	for index, group := range groups {
		for _, anchor := range group {
			if name != "" && model.NormalizeName(anchor.Contact.Name) == name {
				return index
			}
		}
	}
	keeper := 0
	for index := 1; index < len(groups); index++ {
		if groups[index][0].SourceID < groups[keeper][0].SourceID {
			keeper = index
		}
	}
	return keeper
}

func sourceContactsMatch(left, right model.SourceContact, policy contactMatchPolicy) bool {
	return len(sharedIdentityKeys(left, right, policy)) > 0
}

func sharedIdentityKeys(left, right model.SourceContact, policy contactMatchPolicy) []string {
	leftKeys := sourceContactIdentityKeys(left, policy)
	var shared []string
	for key := range sourceContactIdentityKeys(right, policy) {
		if leftKeys[key] && policy.allowsIdentityKey(key) {
			shared = append(shared, key)
		}
	}
	return shared
}

func copyStringSet(values map[string]bool) map[string]bool {
	out := make(map[string]bool, len(values))
	for value := range values {
		out[value] = true
	}
	return out
}

// MoveSourceContact changes only the grouping link. Calling it again with the
// original person ID reverses the move without recreating or flattening the
// source record.
func (s *Store) MoveSourceContact(ctx context.Context, source, sourceID, personID string, now time.Time) error {
	source = strings.ToLower(strings.TrimSpace(source))
	sourceID = strings.TrimSpace(sourceID)
	personID = strings.TrimSpace(personID)
	if source == "" || sourceID == "" || personID == "" {
		return fmt.Errorf("source, source contact id, and person id are required")
	}
	if _, err := s.Person(ctx, personID); err != nil {
		return err
	}
	var previous string
	err := s.database().QueryRowContext(ctx, `select person_id from source_contacts where source = ? and source_id = ?`, source, sourceID).Scan(&previous)
	if err != nil {
		return err
	}
	if _, err := s.database().ExecContext(ctx, `
insert into source_contact_group_overrides(source, source_id, person_id)
values (?, ?, ?)
on conflict(source, source_id) do update set person_id = excluded.person_id`, source, sourceID, personID); err != nil {
		return err
	}
	if previous == personID {
		return nil
	}
	if _, err := s.database().ExecContext(ctx, `update source_contacts set person_id = ?, updated_at = ? where source = ? and source_id = ?`, personID, timeText(now.UTC()), source, sourceID); err != nil {
		return err
	}
	if err := s.rebuildPersonFromSources(ctx, previous, source, now); err != nil {
		return err
	}
	return s.rebuildPersonFromSources(ctx, personID, source, now)
}

func (s *Store) sourceContacts(ctx context.Context, source string) ([]sourceContactRow, error) {
	rows, err := s.database().QueryContext(ctx, `select source, source_id, person_id, contact_json, updated_at from source_contacts where source = ? order by source_id`, source)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []sourceContactRow
	for rows.Next() {
		var row sourceContactRow
		var raw, updatedAt string
		if err := rows.Scan(&row.Source, &row.SourceID, &row.PersonID, &raw, &updatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &row.Contact); err != nil {
			return nil, err
		}
		row.UpdatedAt = parseTime(updatedAt)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) allSourceContacts(ctx context.Context) ([]sourceContactRow, error) {
	rows, err := s.database().QueryContext(ctx, `select source, source_id, person_id, contact_json, updated_at from source_contacts order by source, source_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []sourceContactRow
	for rows.Next() {
		var row sourceContactRow
		var raw, updatedAt string
		if err := rows.Scan(&row.Source, &row.SourceID, &row.PersonID, &raw, &updatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &row.Contact); err != nil {
			return nil, err
		}
		row.UpdatedAt = parseTime(updatedAt)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) sourceContactsForPerson(ctx context.Context, personID string) ([]sourceContactRow, error) {
	rows, err := s.database().QueryContext(ctx, `select source, source_id, person_id, contact_json, updated_at from source_contacts where person_id = ? order by source, source_id`, personID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []sourceContactRow
	for rows.Next() {
		var row sourceContactRow
		var raw, updatedAt string
		if err := rows.Scan(&row.Source, &row.SourceID, &row.PersonID, &raw, &updatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &row.Contact); err != nil {
			return nil, err
		}
		row.UpdatedAt = parseTime(updatedAt)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) saveSourceContact(ctx context.Context, row sourceContactRow) error {
	raw, err := json.Marshal(row.Contact)
	if err != nil {
		return err
	}
	_, err = s.database().ExecContext(ctx, `
insert into source_contacts(source, source_id, person_id, contact_json, updated_at)
values (?, ?, ?, ?, ?)
on conflict(source, source_id) do update set
  person_id = excluded.person_id,
  contact_json = excluded.contact_json,
  updated_at = excluded.updated_at`, row.Source, row.SourceID, row.PersonID, string(raw), timeText(row.UpdatedAt))
	return err
}

func (s *Store) rebuildPersonFromSources(ctx context.Context, personID, reconciledSource string, now time.Time) error {
	return s.rebuildPersonFromSourceSet(ctx, personID, map[string]bool{reconciledSource: true}, nil, now)
}

func (s *Store) rebuildPersonFromSourceSet(ctx context.Context, personID string, reconciledSources map[string]bool, pendingAvatars map[string]*model.SourceAvatar, now time.Time) error {
	person, err := s.Person(ctx, personID)
	if err != nil {
		if errorsIsPersonMissing(err) {
			return nil
		}
		return err
	}
	rows, err := s.sourceContactsForPerson(ctx, personID)
	if err != nil {
		return err
	}
	managed := copyStringSet(reconciledSources)
	for _, row := range rows {
		managed[row.Source] = true
	}
	oldManagedNames := []string{}
	oldManagedTags := []string{}
	oldManagedAccounts := map[string][]string{}
	for source, snapshot := range person.Sources {
		if !managed[source] {
			continue
		}
		oldManagedNames = append(oldManagedNames, snapshot.Names...)
		oldManagedTags = append(oldManagedTags, snapshot.Tags...)
		oldManagedAccounts = mergeAccounts(oldManagedAccounts, snapshot.Accounts)
		delete(person.Sources, source)
	}
	person.Emails = removeManagedValues(person.Emails, managed)
	person.Phones = removeManagedValues(person.Phones, managed)
	person.Addresses = removeManagedValues(person.Addresses, managed)
	person.Tags = subtractStrings(person.Tags, oldManagedTags)
	person.Accounts = subtractAccounts(person.Accounts, oldManagedAccounts)
	previousAvatar := person.Avatar
	if managed[previousAvatar.Source] {
		person.Avatar = model.AvatarRef{}
	}
	if managed["apple"] {
		person.Apple = model.ExternalRef{}
	}
	if managed["google"] {
		person.Google = model.ExternalRef{}
	}
	newNames := []string{}
	for _, row := range rows {
		contact := row.Contact
		contactAvatar := contact.Avatar
		if pending := pendingAvatars[sourceContactKey(row.Source, row.SourceID)]; pending != nil {
			contactAvatar = pending
		} else if contactAvatar != nil && person.Avatar.SHA256 == "" && previousAvatar.Source == row.Source && previousAvatar.SHA256 != "" && previousAvatar.SHA256 == contactAvatar.SHA256 {
			person.Avatar = previousAvatar
		}
		newNames = append(newNames, contact.Name)
		person.Tags = appendMissingStrings(person.Tags, contact.Tags)
		person.Emails = appendMissingValues(person.Emails, contact.Emails, row.Source, model.NormalizeEmail)
		person.Phones = appendMissingValues(person.Phones, contact.Phones, row.Source, model.NormalizePhone)
		person.Addresses = appendMissingValues(person.Addresses, contact.Addresses, row.Source, model.NormalizeAddress)
		person.Accounts = mergeAccounts(person.Accounts, contact.Accounts)
		person.Sources = mergePersonSource(person.Sources, row)
		setExternal(&person, row.Source, contact, row.UpdatedAt)
		setImportedAvatar(&person, contactAvatar, row.Source, row.UpdatedAt)
	}
	if stringIn(person.Name, oldManagedNames) || strings.TrimSpace(person.Name) == "" {
		if len(newNames) > 0 {
			person.Name = newNames[0]
		}
	}
	person.UpdatedAt = now.UTC()
	if len(rows) == 0 && personHasNoIndependentContent(ctx, s, person) {
		_, err := s.database().ExecContext(ctx, `delete from people where id = ?`, person.ID)
		return err
	}
	return s.SavePerson(ctx, person)
}

func sourceContactKey(source, sourceID string) string {
	return source + "\x00" + sourceID
}

func cleanSourceContact(source string, contact model.SourceContact) model.SourceContact {
	contact.Source = source
	contact.ExternalID = strings.TrimSpace(contact.ExternalID)
	contact.Name = strings.Join(strings.Fields(contact.Name), " ")
	contact.Tags = cleanStrings(contact.Tags)
	emailAddressesWithoutMailtoURIScheme := append([]model.ContactValue(nil), contact.Emails...)
	for emailAddressIndex := range emailAddressesWithoutMailtoURIScheme {
		emailAddressesWithoutMailtoURIScheme[emailAddressIndex].Value = model.EmailAddressWithoutMailtoURIScheme(
			emailAddressesWithoutMailtoURIScheme[emailAddressIndex].Value,
		)
	}
	contact.Emails = sourceValues(emailAddressesWithoutMailtoURIScheme, source, model.NormalizeEmail)
	contact.Phones = sourceValues(contact.Phones, source, model.NormalizePhone)
	contact.Addresses = sourceValues(contact.Addresses, source, model.NormalizeAddress)
	contact.Accounts = cleanAccounts(contact.Accounts)
	if !contact.LatestArchiveRecordTimeInvolvingPersonInSourceArchive.IsZero() {
		contact.LatestArchiveRecordTimeInvolvingPersonInSourceArchive =
			contact.LatestArchiveRecordTimeInvolvingPersonInSourceArchive.UTC()
	}
	return contact
}

func sourceContactID(contact model.SourceContact) string {
	if contact.ExternalID != "" {
		return contact.ExternalID
	}
	parts := []string{}
	for _, value := range contact.Emails {
		parts = append(parts, "email:"+model.NormalizeEmail(value.Value))
	}
	for _, value := range contact.Phones {
		parts = append(parts, "phone:"+model.NormalizePhone(value.Value))
	}
	for service, values := range contact.Accounts {
		for _, value := range values {
			parts = append(parts, service+":"+strings.ToLower(value))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "name:"+model.NormalizeName(contact.Name))
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "derived-" + hex.EncodeToString(sum[:8])
}

func personFromSourceContact(contact model.SourceContact, now time.Time) model.Person {
	person := model.NewPerson(contact.Name, now)
	return addSourceContactProjection(person, contact, now)
}

func addSourceContactProjection(person model.Person, contact model.SourceContact, now time.Time) model.Person {
	person.Tags = appendMissingStrings(person.Tags, contact.Tags)
	person.Emails = appendMissingValues(person.Emails, contact.Emails, contact.Source, model.NormalizeEmail)
	person.Phones = appendMissingValues(person.Phones, contact.Phones, contact.Source, model.NormalizePhone)
	person.Addresses = appendMissingValues(person.Addresses, contact.Addresses, contact.Source, model.NormalizeAddress)
	person.Accounts = mergeAccounts(person.Accounts, contact.Accounts)
	setExternal(&person, contact.Source, contact, now)
	setImportedAvatar(&person, contact.Avatar, contact.Source, now)
	return person
}

func mergePersonSource(sources map[string]model.PersonSource, row sourceContactRow) map[string]model.PersonSource {
	if sources == nil {
		sources = map[string]model.PersonSource{}
	}
	current := sources[row.Source]
	current.Names = appendMissingStrings(current.Names, []string{row.Contact.Name})
	current.Tags = appendMissingStrings(current.Tags, row.Contact.Tags)
	for _, value := range row.Contact.Emails {
		current.Emails = appendMissingStrings(current.Emails, []string{value.Value})
	}
	for _, value := range row.Contact.Phones {
		current.Phones = appendMissingStrings(current.Phones, []string{value.Value})
	}
	for _, value := range row.Contact.Addresses {
		current.Addresses = appendMissingStrings(current.Addresses, []string{value.Value})
	}
	current.Accounts = mergeAccounts(current.Accounts, row.Contact.Accounts)
	if row.Contact.LatestArchiveRecordTimeInvolvingPersonInSourceArchive.After(
		current.LatestArchiveRecordTimeInvolvingPersonInSourceArchive,
	) {
		current.LatestArchiveRecordTimeInvolvingPersonInSourceArchive =
			row.Contact.LatestArchiveRecordTimeInvolvingPersonInSourceArchive
	}
	current.MessageCountInvolvingPersonInSourceArchive +=
		row.Contact.MessageCountInvolvingPersonInSourceArchive
	if row.UpdatedAt.After(current.LastSeenAt) {
		current.LastSeenAt = row.UpdatedAt
	}
	sources[row.Source] = current
	return sources
}

func removeManagedValues(values []model.ContactValue, managed map[string]bool) []model.ContactValue {
	out := values[:0]
	for _, value := range values {
		if !managed[strings.ToLower(strings.TrimSpace(value.Source))] {
			out = append(out, value)
		}
	}
	return out
}

func subtractStrings(values, remove []string) []string {
	removed := map[string]bool{}
	for _, value := range remove {
		removed[strings.ToLower(strings.TrimSpace(value))] = true
	}
	out := values[:0]
	for _, value := range values {
		if !removed[strings.ToLower(strings.TrimSpace(value))] {
			out = append(out, value)
		}
	}
	return out
}

func subtractAccounts(accounts, remove map[string][]string) map[string][]string {
	out := map[string][]string{}
	for service, values := range accounts {
		out[service] = subtractStrings(values, remove[service])
		if len(out[service]) == 0 {
			delete(out, service)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func stringIn(value string, values []string) bool {
	key := model.NormalizeName(value)
	for _, candidate := range values {
		if key != "" && key == model.NormalizeName(candidate) {
			return true
		}
	}
	return false
}

func sameSourceContact(a, b model.SourceContact) bool {
	a.Source, b.Source = "", ""
	rawA, _ := json.Marshal(a)
	rawB, _ := json.Marshal(b)
	return string(rawA) == string(rawB)
}

func personHasNoIndependentContent(ctx context.Context, s *Store, person model.Person) bool {
	if person.PersonRelationshipOrContextDescription != "" || person.Body != "" || len(person.Sources) > 0 || len(person.Emails) > 0 || len(person.Phones) > 0 || len(person.Addresses) > 0 || len(person.Accounts) > 0 || len(person.Tags) > 0 {
		return false
	}
	var count int
	if err := s.database().QueryRowContext(ctx, `select count(*) from notes where person_id = ?`, person.ID).Scan(&count); err != nil {
		return false
	}
	return count == 0
}

func errorsIsPersonMissing(err error) bool {
	return errors.Is(err, ErrPersonNotFound)
}
