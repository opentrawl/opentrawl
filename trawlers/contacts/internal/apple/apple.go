package apple

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/opentrawl/opentrawl/trawlers/contacts/internal/model"
)

func ActionableReadError(err error) error {
	switch sourceStateForError(err) {
	case SourceNeedsFullDiskAccess:
		return fmt.Errorf("cannot read Apple Contacts; grant OpenTrawl Full Disk Access in System Settings > Privacy & Security > Full Disk Access: %w", err)
	case SourceInvalid:
		return fmt.Errorf("could not read Apple Contacts data: %w", err)
	default:
		return fmt.Errorf("could not access Apple Contacts: %w", err)
	}
}

type SourceState string

const (
	SourceReady               SourceState = "ready"
	SourceNeedsFullDiskAccess SourceState = "needs_full_disk_access"
	SourceUnavailable         SourceState = "unavailable"
	SourceInvalid             SourceState = "invalid"
)

type invalidSourceError struct {
	Path string
	Err  error
}

func (e invalidSourceError) Error() string {
	return "invalid Apple AddressBook source " + e.Path + ": " + e.Err.Error()
}

func (e invalidSourceError) Unwrap() error {
	return e.Err
}

func isSourcePermissionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "permission denied") ||
		strings.Contains(message, "operation not permitted") ||
		strings.Contains(message, "not authorized") ||
		strings.Contains(message, "authorization denied")
}

func sourceStateForError(err error) SourceState {
	if err == nil {
		return SourceReady
	}
	var invalidErr invalidSourceError
	if errors.As(err, &invalidErr) {
		return SourceInvalid
	}
	if isSourcePermissionError(err) {
		return SourceNeedsFullDiskAccess
	}
	return SourceUnavailable
}

type Contact struct {
	Identifier string
	FirstName  string
	LastName   string
	FullName   string
	Emails     []LabeledContactValue
	Phones     []LabeledContactValue
	Addresses  []LabeledContactValue
	AvatarData []byte
}

type LabeledContactValue struct {
	Value      string
	AppleLabel string
}

func (c Contact) Name() string {
	if strings.TrimSpace(c.FullName) != "" {
		return strings.TrimSpace(c.FullName)
	}
	return strings.TrimSpace(strings.Join([]string{c.FirstName, c.LastName}, " "))
}

func (c Contact) SourceContact(includeAvatar bool) model.SourceContact {
	out := model.SourceContact{Source: "apple", ExternalID: c.Identifier, Name: c.Name()}
	out.Emails = archivedContactValues(c.Emails)
	out.Phones = archivedContactValues(c.Phones)
	out.Addresses = archivedContactValues(c.Addresses)
	if includeAvatar && len(c.AvatarData) > 0 {
		out.Avatar = &model.SourceAvatar{Data: append([]byte(nil), c.AvatarData...)}
	}
	return out
}

func archivedContactValues(values []LabeledContactValue) []model.ContactValue {
	archived := make([]model.ContactValue, 0, len(values))
	for _, value := range values {
		archived = append(archived, model.ContactValue{Value: value.Value, Label: contactValueLabel(value.AppleLabel)})
	}
	return archived
}

// contactValueLabel reads Apple's own labels, stored as _$!<Mobile>!$_, and
// keeps a label the person typed as it is.
func contactValueLabel(appleLabel string) string {
	appleOwnLabel, isAppleOwnLabel := strings.CutPrefix(appleLabel, "_$!<")
	if !isAppleOwnLabel {
		return appleLabel
	}
	return strings.ToLower(strings.TrimSuffix(appleOwnLabel, ">!$_"))
}

func ToSourceContacts(contacts []Contact, includeAvatars bool) []model.SourceContact {
	out := make([]model.SourceContact, 0, len(contacts))
	for _, contact := range contacts {
		if strings.TrimSpace(contact.Name()) == "" {
			continue
		}
		out = append(out, contact.SourceContact(includeAvatars))
	}
	return out
}
