package archive

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/imessage/internal/addressbook"
	"github.com/opentrawl/opentrawl/trawlers/imessage/internal/messages"
	"github.com/opentrawl/opentrawl/trawlkit/state"
	"github.com/opentrawl/opentrawl/trawlkit/store"
)

const (
	updateSource      = "imessage"
	updateEntityType  = "update"
	stateLastUpdateAt = "last_update_at"
)

type Store struct {
	store *store.Store
}

func Use(st *store.Store) *Store {
	return &Store{store: st}
}

// UpdateInto replaces the archive with what Messages and Contacts hold now.
func UpdateInto(ctx context.Context, opened *store.Store) (UpdateResult, error) {
	totalStarted := time.Now()
	data, err := messages.ExtractArchive(ctx, messages.DefaultChatDBPath())
	if err != nil {
		return UpdateResult{}, err
	}
	extractElapsed := time.Since(totalStarted)
	contactsStarted := time.Now()
	contactNames, err := addressbook.Extract(ctx, addressbook.DefaultStorePaths())
	if err != nil {
		return UpdateResult{}, err
	}
	contactsElapsed := time.Since(contactsStarted)
	mapStarted := time.Now()
	contactMappings := applyContactNames(&data, contactNames)
	ownerHandles := applyOwnerHandles(&data, contactNames, contactMappings)
	mapElapsed := time.Since(mapStarted)
	if _, err := opened.DB().ExecContext(ctx, schema+state.Schema); err != nil {
		return UpdateResult{}, fmt.Errorf("apply current iMessage archive schema: %w", err)
	}
	writeStarted := time.Now()
	if err := Use(opened).ReplaceAll(ctx, data, contactMappings, ownerHandles, writeStarted.UTC()); err != nil {
		return UpdateResult{}, err
	}
	return UpdateResult{
		Chats:           len(data.Chats),
		Participants:    len(data.Participants),
		Messages:        len(data.Messages),
		ExtractElapsed:  extractElapsed,
		ContactsElapsed: contactsElapsed,
		MapElapsed:      mapElapsed,
		WriteElapsed:    time.Since(writeStarted),
		TotalElapsed:    time.Since(totalStarted),
	}, nil
}

func (s *Store) ReplaceAll(ctx context.Context, data messages.ArchiveData, contactMappings []ContactMapping, ownerHandles []OwnerHandle, updatedAt time.Time) error {
	return s.store.WithTx(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"messages_fts", "messages", "chat_messages", "chat_participants", "chats", "handles", "contact_mappings", "owner_handles", "update_state"} {
			if _, err := tx.ExecContext(ctx, "delete from "+table); err != nil {
				return err
			}
		}
		for _, h := range data.Handles {
			if _, err := tx.ExecContext(ctx, insertHandlesSQL, h.SourceRowID, h.ID, h.Service, h.UncanonicalizedID, h.DisplayName); err != nil {
				return err
			}
		}
		for _, mapping := range contactMappings {
			if _, err := tx.ExecContext(ctx, insertContactMappingSQL, mapping.Kind, mapping.NormalizedHandle, mapping.ContactKey, mapping.DisplayName); err != nil {
				return err
			}
		}
		for _, c := range data.Chats {
			_, err := tx.ExecContext(ctx, insertChatsSQL,
				c.SourceRowID, c.GUID, c.ChatIdentifier, c.ServiceName, c.DisplayName, c.RoomName, boolInt(c.IsArchived))
			if err != nil {
				return err
			}
		}
		for _, p := range data.Participants {
			if _, err := tx.ExecContext(ctx, insertChatParticipantsSQL, p.ChatRowID, p.HandleRowID); err != nil {
				return err
			}
		}
		for _, cm := range data.ChatMessages {
			if _, err := tx.ExecContext(ctx, insertChatMessagesSQL, cm.ChatRowID, cm.MessageRowID); err != nil {
				return err
			}
		}
		for _, m := range data.Messages {
			_, err := tx.ExecContext(ctx, insertMessagesSQL,
				m.SourceRowID,
				m.GUID,
				m.HandleRowID,
				m.Date,
				m.Service,
				m.Account,
				boolInt(m.IsFromMe),
				m.Text,
				boolInt(m.HasAttachments),
				boolInt(m.IsRead),
				m.IsForward,
				m.ItemType,
				m.GroupActionType,
				m.MessageActionType,
				m.AssociatedMessageType,
			)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, insertMessagesFTSSQL, m.SourceRowID, m.Text); err != nil {
				return err
			}
		}
		for _, h := range ownerHandles {
			if _, err := tx.ExecContext(ctx, `insert or ignore into owner_handles(kind, normalized_handle) values(?, ?)`, h.Kind, h.NormalizedHandle); err != nil {
				return err
			}
		}
		return state.New(tx).Set(ctx, updateSource, updateEntityType, stateLastUpdateAt, updatedAt.UTC().Format(time.RFC3339))
	})
}

func applyContactNames(data *messages.ArchiveData, names []addressbook.ContactName) []ContactMapping {
	if len(names) == 0 {
		return nil
	}
	lookup := addressbook.NewLookup(names)
	seen := map[string]ContactMapping{}
	for i := range data.Handles {
		name, ok := lookup.Match(data.Handles[i].ID)
		if !ok {
			continue
		}
		data.Handles[i].DisplayName = name.DisplayName
		key := name.Kind + ":" + name.Handle
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = ContactMapping{
			Kind:             name.Kind,
			NormalizedHandle: name.Handle,
			ContactKey:       name.ContactKey,
			DisplayName:      name.DisplayName,
		}
	}
	out := make([]ContactMapping, 0, len(seen))
	for _, mapping := range seen {
		out = append(out, mapping)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].NormalizedHandle < out[j].NormalizedHandle
	})
	return out
}
