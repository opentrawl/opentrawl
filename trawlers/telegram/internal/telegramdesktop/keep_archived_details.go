package telegramdesktop

import (
	"context"

	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/store"
)

// KeepArchivedDetails completes messages and contacts from Telegram's cloud
// with what the archive already holds. Only Telegram for macOS supplies the
// file of a photo, the address of a link, a poll or a location, and a contact
// that the cloud sends without its phone number keeps the archived one.
func KeepArchivedDetails(ctx context.Context, archive *store.Store, contactsByJID map[string]store.Contact, result *ImportResult) error {
	sourcePKs := make([]int64, len(result.Messages))
	for index := range result.Messages {
		sourcePKs[index] = result.Messages[index].SourcePK
	}
	archivedMessages, err := archive.MessagesBySourcePKs(ctx, sourcePKs)
	if err != nil {
		return err
	}
	archivedMessagesBySourcePK := make(map[int64]store.Message, len(archivedMessages))
	for _, message := range archivedMessages {
		archivedMessagesBySourcePK[message.SourcePK] = message
	}
	for index := range result.Messages {
		if archived, found := archivedMessagesBySourcePK[result.Messages[index].SourcePK]; found {
			keepArchivedMessageDetails(&result.Messages[index], archived)
		}
	}
	for index := range result.Contacts {
		contact := &result.Contacts[index]
		keepArchivedContactDetails(contact, contactsByJID[contact.JID])
		contactsByJID[contact.JID] = *contact
	}
	return nil
}

// A file that is already archived is kept, even when Telegram no longer
// reports one for the message.
func keepArchivedMessageDetails(next *store.Message, archived store.Message) {
	if next.MediaPath == "" && archived.MediaPath != "" {
		next.MediaPath = archived.MediaPath
		next.MediaSize = archived.MediaSize
		if next.MediaType == "" {
			next.MediaType = archived.MediaType
		}
	}
	if next.MediaType != "" && next.MediaTitle == "" {
		next.MediaTitle = archived.MediaTitle
	}
	if next.MetadataType == "" {
		next.MetadataType = archived.MetadataType
		next.MetadataTitle = archived.MetadataTitle
		next.MetadataURL = archived.MetadataURL
		next.MetadataJSON = archived.MetadataJSON
	}
}

func keepArchivedContactDetails(next *store.Contact, archived store.Contact) {
	next.PeerType = firstNonEmpty(next.PeerType, archived.PeerType)
	next.Phone = firstNonEmpty(next.Phone, archived.Phone)
	next.FullName = firstNonEmpty(next.FullName, archived.FullName)
	next.FirstName = firstNonEmpty(next.FirstName, archived.FirstName)
	next.LastName = firstNonEmpty(next.LastName, archived.LastName)
	next.Username = firstNonEmpty(next.Username, archived.Username)
}
