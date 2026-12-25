package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/state"
)

// ReplaceAll makes the archive hold what WhatsApp holds now.
func (s *Store) ReplaceAll(ctx context.Context, importedAt time.Time, contacts []Contact, chats []Chat, participants []GroupParticipant, messages []Message) error {
	return s.store.WithTx(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"messages_fts", "messages", "group_participants", "chats", "contacts"} {
			if _, err := tx.ExecContext(ctx, "delete from "+table); err != nil {
				return fmt.Errorf("empty %s: %w", table, err)
			}
		}
		for _, c := range contacts {
			if _, err := tx.ExecContext(ctx, `insert into contacts(jid, phone, full_name, first_name, last_name, business_name, username, lid) values(?,?,?,?,?,?,?,?)`,
				c.JID, c.Phone, c.FullName, c.FirstName, c.LastName, c.BusinessName, c.Username, c.LID); err != nil {
				return fmt.Errorf("write contact: %w", err)
			}
		}
		for _, c := range chats {
			if _, err := tx.ExecContext(ctx, `insert into chats(jid, kind, name, unread_count) values(?,?,?,?)`,
				c.JID, c.Kind, c.Name, c.UnreadCount); err != nil {
				return fmt.Errorf("write chat: %w", err)
			}
		}
		for _, p := range participants {
			if _, err := tx.ExecContext(ctx, `insert into group_participants(group_jid, user_jid, contact_name, is_active) values(?,?,?,?)`,
				p.GroupJID, p.UserJID, p.ContactName, boolInt(p.IsActive)); err != nil {
				return fmt.Errorf("write group participant: %w", err)
			}
		}
		if err := insertMessages(ctx, tx, messages); err != nil {
			return err
		}
		return state.New(tx).Set(ctx, updateSource, updateEntityType, stateLastImportAt, importedAt.Format(time.RFC3339Nano))
	})
}

func insertMessages(ctx context.Context, tx *sql.Tx, messages []Message) error {
	insertMessage, err := tx.PrepareContext(ctx, `insert into messages(source_pk, chat_jid, chat_name, msg_id, sender_jid, sender_name, ts, from_me, text, raw_type, message_type, media_type, media_title, media_path, media_url, media_size) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer func() { _ = insertMessage.Close() }()
	insertSearchText, err := tx.PrepareContext(ctx, `insert into messages_fts(rowid, text, chat, sender, media) values(?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer func() { _ = insertSearchText.Close() }()
	for _, m := range messages {
		inserted, err := insertMessage.ExecContext(ctx,
			m.SourcePK, m.ChatJID, m.ChatName, m.MessageID, m.SenderJID, m.SenderName, unix(m.Timestamp), boolInt(m.FromMe),
			m.Text, m.RawType, m.MessageType, m.MediaType, m.MediaTitle, m.MediaPath, m.MediaURL, m.MediaSize)
		if err != nil {
			return fmt.Errorf("write message: %w", err)
		}
		rowID, err := inserted.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := insertSearchText.ExecContext(ctx, rowID, messageTextForFullTextSearchIndex(m), m.ChatName, m.SenderName,
			strings.TrimSpace(m.MediaTitle+" "+m.MediaType)); err != nil {
			return fmt.Errorf("write message search text: %w", err)
		}
	}
	return nil
}
