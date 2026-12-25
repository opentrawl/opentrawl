package store

import (
	"context"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/state"
)

func (s *Store) Status(ctx context.Context) (Status, error) {
	var out Status
	var newestMessageUnix int64
	if err := s.db.QueryRowContext(ctx, `select (select count(*) from chats), count(*), coalesce(max(ts), 0) from messages`).
		Scan(&out.Chats, &out.Messages, &newestMessageUnix); err != nil {
		return Status{}, err
	}
	out.NewestMessage = fromUnix(newestMessageUnix)
	lastImport, imported, err := state.New(s.db).Get(ctx, updateSource, updateEntityType, stateLastImportAt)
	if err != nil {
		return Status{}, err
	}
	if imported {
		if out.LastImportAt, err = time.Parse(time.RFC3339Nano, lastImport.Value); err != nil {
			return Status{}, err
		}
	}
	return out, nil
}

// ListChats lists the conversations with the newest message first. A limit of
// zero lists them all.
func (s *Store) ListChats(ctx context.Context, limit int, onlyUnread bool) ([]Chat, error) {
	if limit <= 0 {
		limit = -1 // SQLite reads this as no limit.
	}
	unreadCondition := ""
	if onlyUnread {
		unreadCondition = "where c.unread_count > 0"
	}
	rows, err := s.db.QueryContext(ctx, `
select c.jid, c.kind, c.name, c.unread_count, coalesce(max(m.ts), 0) as last_message_at
from chats c
left join messages m on m.chat_jid = c.jid
`+unreadCondition+`
group by c.jid
order by last_message_at desc
limit ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var chats []Chat
	for rows.Next() {
		var chat Chat
		var lastMessageUnix int64
		if err := rows.Scan(&chat.JID, &chat.Kind, &chat.Name, &chat.UnreadCount, &lastMessageUnix); err != nil {
			return nil, err
		}
		chat.Name = normalizeWhoIdentity(chat.Name)
		chat.LastMessageAt = fromUnix(lastMessageUnix)
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}
