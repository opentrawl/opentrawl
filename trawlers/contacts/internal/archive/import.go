package archive

import (
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/contacts/internal/avatar"
	"github.com/opentrawl/opentrawl/trawlers/contacts/internal/model"
)

func sourceValues(values []model.ContactValue, source string, normalize func(string) string) []model.ContactValue {
	out := make([]model.ContactValue, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		key := normalize(value.Value)
		if key == "" || seen[key] {
			continue
		}
		value.Source = source
		if value.Label == "" {
			value.Label = "other"
		}
		if len(out) == 0 {
			value.Primary = true
		}
		out = append(out, value)
		seen[key] = true
	}
	return out
}

func mergeAccounts(existing map[string][]string, incoming map[string][]string) map[string][]string {
	if len(incoming) == 0 {
		return existing
	}
	if existing == nil {
		existing = map[string][]string{}
	}
	for service, values := range cleanAccounts(incoming) {
		existing[service] = appendMissingStrings(existing[service], values)
	}
	return existing
}

// contactMatchPolicy is the single policy boundary for identity grouping.
//
// Source contacts are graph nodes. A normalised account, email or phone is an
// edge that may join two nodes into one Person. A person writes an address book
// by hand, so an identifier on two of its cards may be shared (for example, a
// household landline), and ambiguousIdentityKeys removes that edge everywhere.
// In a message archive the address is the correspondent, so two entries with
// the same address are the same Person. Provider record IDs remain
// authoritative for tracking one source contact across updates. Display names
// are not identity evidence. The source-contact -> person_id link stores the
// grouping; source facts themselves are never flattened or deleted by a merge.
type contactMatchPolicy struct {
	ambiguousIdentityKeys map[string]bool
	// An address book often stores a number as dialled inside its country, such
	// as 06..., while messaging apps store +316.... The two are one number when
	// exactly one archived international number ends in the national digits.
	internationalPhoneByNationalPhone map[string]string
}

func (p contactMatchPolicy) allowsIdentityKey(key string) bool {
	return key != "" && !p.ambiguousIdentityKeys[key]
}

func matchContact(people []model.Person, contact model.SourceContact, policy contactMatchPolicy) int {
	for i, person := range people {
		if accountsOverlap(person.Accounts, contact.Accounts, policy) {
			return i
		}
	}
	for i, person := range people {
		switch contact.Source {
		case "apple":
			if contact.ExternalID != "" && person.Apple.ID == contact.ExternalID {
				return i
			}
		case "google":
			if contact.ExternalID != "" && person.Google.Resource == contact.ExternalID {
				return i
			}
		}
	}
	for i, person := range people {
		for _, email := range contact.Emails {
			key := emailIdentityKey(email.Value)
			if policy.allowsIdentityKey(key) && personHasEmail(person, strings.TrimPrefix(key, "email:")) {
				return i
			}
		}
	}
	for i, person := range people {
		for _, phone := range contact.Phones {
			key := policy.phoneIdentityKey(phone.Value)
			if policy.allowsIdentityKey(key) && personHasPhone(person, key, policy) {
				return i
			}
		}
	}
	return -1
}

func strongIdentifiersContradict(person model.Person, contact model.SourceContact, policy contactMatchPolicy) bool {
	if valuesContradict(contactValueSet(person.Emails, emailIdentityKey, policy), contactValueSet(contact.Emails, emailIdentityKey, policy)) {
		return true
	}
	if valuesContradict(contactValueSet(person.Phones, policy.phoneIdentityKey, policy), contactValueSet(contact.Phones, policy.phoneIdentityKey, policy)) {
		return true
	}
	for service, incoming := range cleanAccounts(contact.Accounts) {
		if valuesContradict(accountValueSet(service, person.Accounts[service], policy), accountValueSet(service, incoming, policy)) {
			return true
		}
	}
	return false
}

func contactValueSet(values []model.ContactValue, identityKey func(string) string, policy contactMatchPolicy) map[string]bool {
	out := map[string]bool{}
	for _, value := range values {
		if key := identityKey(value.Value); policy.allowsIdentityKey(key) {
			out[key] = true
		}
	}
	return out
}

func valuesContradict(existing, incoming map[string]bool) bool {
	if len(existing) == 0 || len(incoming) == 0 {
		return false
	}
	for value := range incoming {
		if existing[value] {
			return false
		}
	}
	return true
}

func accountsOverlap(existing map[string][]string, incoming map[string][]string, policy contactMatchPolicy) bool {
	for service, values := range cleanAccounts(incoming) {
		current := existing[service]
		for _, value := range values {
			if !policy.allowsIdentityKey(accountIdentityKey(service, value)) {
				continue
			}
			for _, cur := range current {
				if strings.EqualFold(strings.TrimSpace(cur), strings.TrimSpace(value)) {
					return true
				}
			}
		}
	}
	return false
}

func emailIdentityKey(value string) string {
	if value = model.NormalizeEmailForIdentityMatching(value); value != "" {
		return "email:" + value
	}
	return ""
}

func (p contactMatchPolicy) phoneIdentityKey(value string) string {
	value = model.NormalizePhone(value)
	if international := p.internationalPhoneByNationalPhone[value]; international != "" {
		value = international
	}
	if value != "" {
		return "phone:" + value
	}
	return ""
}

func accountIdentityKey(service, value string) string {
	service = strings.ToLower(strings.TrimSpace(service))
	value = strings.ToLower(strings.TrimSpace(value))
	if service == "" || value == "" {
		return ""
	}
	return "account:" + service + ":" + value
}

func accountValueSet(service string, values []string, policy contactMatchPolicy) map[string]bool {
	out := map[string]bool{}
	for _, value := range values {
		if key := accountIdentityKey(service, value); policy.allowsIdentityKey(key) {
			out[key] = true
		}
	}
	return out
}

func personHasEmail(person model.Person, email string) bool {
	for _, value := range person.Emails {
		if model.NormalizeEmailForIdentityMatching(value.Value) == email {
			return true
		}
	}
	return false
}

func personHasPhone(person model.Person, phoneKey string, policy contactMatchPolicy) bool {
	for _, value := range person.Phones {
		if policy.phoneIdentityKey(value.Value) == phoneKey {
			return true
		}
	}
	return false
}

func setExternal(person *model.Person, source string, contact model.SourceContact, now time.Time) {
	switch source {
	case "apple":
		if contact.ExternalID == "" {
			return
		}
		person.Apple.ID = contact.ExternalID
		person.Apple.LastSeenAt = now.UTC()
	case "google":
		if contact.ExternalID == "" && contact.ETag == "" {
			return
		}
		person.Google.Resource = contact.ExternalID
		person.Google.ETag = contact.ETag
		person.Google.LastSeenAt = now.UTC()
	}
}

func setImportedAvatar(person *model.Person, incoming *model.SourceAvatar, source string, now time.Time) {
	if incoming == nil || len(incoming.Data) == 0 {
		return
	}
	inspected, err := avatar.InspectBytes(incoming.Data)
	if err != nil {
		return
	}
	incoming.MIME = inspected.MIME
	incoming.SHA256 = inspected.SHA256
	if person.Avatar.SHA256 == inspected.SHA256 {
		return
	}
	if len(person.Avatar.Data) > 0 && person.Avatar.Source != "" && person.Avatar.Source != source {
		return
	}
	person.Avatar = model.AvatarRef{
		Source:    source,
		MIME:      inspected.MIME,
		SHA256:    inspected.SHA256,
		Data:      inspected.Data,
		UpdatedAt: now.UTC(),
	}
}
