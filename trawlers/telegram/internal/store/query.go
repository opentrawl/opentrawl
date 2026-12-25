package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

func (s *Store) Status(ctx context.Context) (Status, error) {
	var out Status
	var successfullyCompletedAtUnixMilliseconds int64
	err := s.db.QueryRowContext(ctx, `
select archive_message_count,
	archive_conversation_count,
	archive_source_path,
	successfully_completed_at_unix_milliseconds
from last_successfully_completed_archive_update
where last_successfully_completed_archive_update_id = 1`).Scan(
		&out.ArchiveMessageCountAfterLastSuccessfullyCompletedUpdate,
		&out.ArchiveConversationCountAfterLastSuccessfullyCompletedUpdate,
		&out.ArchiveSourcePathUsedByLastSuccessfullyCompletedUpdate,
		&successfullyCompletedAtUnixMilliseconds,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.LastSuccessfullyCompletedArchiveUpdateTime = time.UnixMilli(successfullyCompletedAtUnixMilliseconds).UTC()
	out.HasSuccessfullyCompletedArchiveUpdate = true
	var newestMessageAtUnix sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `select max(last_message_at) from chats where last_message_at > 0`).Scan(&newestMessageAtUnix); err != nil {
		return out, err
	}
	if newestMessageAtUnix.Valid && newestMessageAtUnix.Int64 > 0 {
		out.NewestArchivedMessageTime = fromUnix(newestMessageAtUnix.Int64)
	}
	return out, nil
}

func (s *Store) ListChats(ctx context.Context, limit int, unread bool) ([]Chat, error) {
	if limit <= 0 {
		limit = -1 // SQLite LIMIT -1 is unbounded.
	}
	having := ""
	if unread {
		having = "having sum(unread_count) > 0"
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
with conversation_totals_across_provider_migrations as (
	select account_scoped_conversation_identifier_for_conversation_across_telegram_migrations,
		max(last_message_at) as last_message_at,
		sum(unread_count) as unread_count
	from chats
	group by account_scoped_conversation_identifier_for_conversation_across_telegram_migrations
	%s
)
select conversation_totals.account_scoped_conversation_identifier_for_conversation_across_telegram_migrations,
	current_conversation.kind,
	current_conversation.name,
	current_conversation.username,
	conversation_totals.last_message_at,
	conversation_totals.unread_count
from conversation_totals_across_provider_migrations conversation_totals
join chats current_conversation
	on cast(current_conversation.id as text) =
		conversation_totals.account_scoped_conversation_identifier_for_conversation_across_telegram_migrations
order by conversation_totals.last_message_at desc
limit ?`, having), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]Chat, 0)
	for rows.Next() {
		var c Chat
		var ts int64
		if err := rows.Scan(
			&c.JID,
			&c.Kind,
			&c.Name,
			&c.Username,
			&ts,
			&c.UnreadCount,
		); err != nil {
			return nil, err
		}
		c.AccountScopedConversationIdentifierForConversationAcrossTelegramMigrations = c.JID
		c.LastMessageAt = fromUnix(ts)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, s.nameSelfChat(ctx, out)
}

const storedMessageColumns = `m.source_pk,m.chat_jid,coalesce(m.chat_name,''),m.msg_id,coalesce(m.sender_jid,''),coalesce(m.sender_name,''),m.ts,coalesce(m.edit_ts,0),m.from_me,coalesce(m.text,''),coalesce(m.message_type,''),coalesce(m.media_type,''),coalesce(m.media_title,''),coalesce(m.media_path,''),coalesce(m.media_size,0),coalesce(m.metadata_type,''),coalesce(m.metadata_title,''),coalesce(m.metadata_url,''),coalesce(m.metadata_json,''),coalesce(m.topic_id,''),coalesce(m.reply_to_msg_id,''),coalesce(m.reply_to_chat_jid,''),coalesce(m.thread_id,''),coalesce(m.forward_json,''),coalesce(m.reactions_json,''),coalesce(m.views,0),coalesce(m.forwards,0),coalesce(m.replies_count,0),coalesce(m.pinned,0)`

// messageColumns are the columns of messages m that scanMessage reads.
const messageColumns = storedMessageColumns + `,coalesce((select kind from chats where chats.id = cast(m.chat_jid as integer)),'')`

type messageScanner interface {
	Scan(dest ...any) error
}

// scanMessage reads messageColumns and any further columns of the row.
func scanMessage(scanner messageScanner, furtherColumns ...any) (Message, error) {
	var m Message
	var ts, editTS int64
	var fromMe, pinned int
	if err := scanner.Scan(append([]any{
		&m.SourcePK, &m.ChatJID, &m.ChatName, &m.MessageID, &m.SenderJID, &m.SenderName, &ts, &editTS, &fromMe, &m.Text,
		&m.MessageType, &m.MediaType, &m.MediaTitle, &m.MediaPath, &m.MediaSize,
		&m.MetadataType, &m.MetadataTitle, &m.MetadataURL, &m.MetadataJSON,
		&m.TopicID, &m.ReplyToID, &m.ReplyToChat, &m.ThreadID, &m.ForwardJSON, &m.ReactionsJSON,
		&m.Views, &m.Forwards, &m.RepliesCount, &pinned, &m.ChatKind,
	}, furtherColumns...)...); err != nil {
		return Message{}, err
	}
	m.Timestamp = fromUnix(ts)
	m.EditTime = fromUnix(editTS)
	m.FromMe = fromMe != 0
	m.Pinned = pinned != 0
	return m, nil
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer func() { _ = rows.Close() }()
	var messages []Message
	for rows.Next() {
		message, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func (s *Store) Messages(ctx context.Context, filter MessageFilter) ([]Message, error) {
	return s.messages(ctx, filter, false)
}

// MessagesBySourcePKs reads only the messages asked for, so that a page of
// cloud history does not cost a scan of the whole archive.
func (s *Store) MessagesBySourcePKs(ctx context.Context, sourcePKs []int64) ([]Message, error) {
	const batchSize = 500 // Stay comfortably below SQLite's variable limit.
	if len(sourcePKs) == 0 {
		return nil, nil
	}
	out := make([]Message, 0, len(sourcePKs))
	for start := 0; start < len(sourcePKs); start += batchSize {
		end := min(start+batchSize, len(sourcePKs))
		placeholders := strings.TrimSuffix(strings.Repeat("?,", end-start), ",")
		args := make([]any, 0, end-start)
		for _, sourcePK := range sourcePKs[start:end] {
			args = append(args, sourcePK)
		}
		rows, err := s.db.QueryContext(ctx, `select `+messageColumns+` from messages m where m.source_pk in (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		messages, err := scanMessages(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, messages...)
	}
	return out, nil
}

// MessageExists answers the hot incremental-history boundary check without
// materialising the lifetime archive in memory.
func (s *Store) MessageExists(ctx context.Context, sourcePK int64) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `select exists(select 1 from messages where source_pk = ?)`, sourcePK).Scan(&exists)
	return exists != 0, err
}

func (s *Store) Search(ctx context.Context, filter MessageFilter) ([]Message, error) {
	if strings.TrimSpace(filter.Query) == "" {
		if !filter.AllowsFilterOnlySearch() {
			return nil, errors.New("search query required")
		}
		return s.messages(ctx, filter, false)
	}
	return s.messages(ctx, filter, true)
}

func (s *Store) messages(ctx context.Context, filter MessageFilter, search bool) ([]Message, error) {
	var err error
	filter, err = s.resolveWhoFilter(ctx, filter)
	if err != nil {
		return nil, err
	}
	if filter.Limit <= 0 {
		filter.Limit = -1 // SQLite LIMIT -1 is unbounded.
	}
	query := `select ` + messageColumns + ` from messages m where 1=1`
	args := []any{}
	if search {
		ftsQuery, err := ckstore.FTS5TermsInTextAndMediaColumns(filter.Query)
		if err != nil {
			return nil, err
		}
		query = `select ` + messageColumns + `,
` + ckstore.FTS5MarkedSearchResultSnippetSQLExpression("messages_fts", 0) + `,
` + ckstore.FTS5MarkedSearchResultSnippetSQLExpression("messages_fts", 3) + `
from messages_fts f
join messages m on m.rowid=f.rowid
where messages_fts match ?`
		args = append(args, ftsQuery)
	}
	query, args = appendMessageConditions(query, args, filter)
	if search {
		query += " order by ts desc, source_pk desc limit ?"
	} else if filter.Asc {
		query += " order by ts asc, source_pk asc limit ?"
	} else {
		query += " order by ts desc, source_pk desc limit ?"
	}
	args = append(args, filter.Limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make([]Message, 0)
	for rows.Next() {
		var messageTextMatch, mediaMatch string
		var searchColumns []any
		if search {
			searchColumns = []any{&messageTextMatch, &mediaMatch}
		}
		m, err := scanMessage(rows, searchColumns...)
		if err != nil {
			return nil, err
		}
		if search {
			m.SearchMatches = telegramMessageSearchMatchesFromMarkedText(
				messageTextMatch,
				mediaMatch,
				m.MediaType,
			)
			m.Snippet = ckstore.FTS5Snippet(messageSnippetText(m), "")
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.humanizeMessages(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// appendMessageConditions restricts a query over messages m. A conversation
// that Telegram moved from a group to a supergroup includes both.
func appendMessageConditions(query string, args []any, filter MessageFilter) (string, []any) {
	if filter.ChatJID != "" {
		query += ` and m.chat_jid in (
select cast(id as text)
from chats
where account_scoped_conversation_identifier_for_conversation_across_telegram_migrations = ?
)`
		args = append(args, filter.ChatJID)
	}
	if filter.Sender != "" {
		query += " and m.sender_jid = ?"
		args = append(args, filter.Sender)
	}
	if filter.After != nil {
		query += " and m.ts >= ?"
		args = append(args, unix(*filter.After))
	}
	if filter.Before != nil {
		query += " and m.ts <= ?"
		args = append(args, unix(*filter.Before))
	}
	if filter.FromMe != nil {
		query += " and m.from_me = ?"
		args = append(args, boolInt(*filter.FromMe))
	}
	if filter.HasMedia {
		query += " and m.media_type <> ''"
	}
	if filter.Pinned {
		query += " and m.pinned <> 0"
	}
	return appendWhoParticipantFilter(query, args, "m.", filter)
}

func telegramMessageSearchMatchesFromMarkedText(
	messageTextMatch string,
	mediaMatch string,
	providerMediaType string,
) []MessageSearchMatch {
	markedTextByField := []struct {
		field      string
		markedText string
	}{
		{field: "Message", markedText: messageTextMatch},
		{
			field: "Media",
			markedText: removeFinalProviderMediaTypeFromMarkedMediaSearchText(
				mediaMatch,
				providerMediaType,
			),
		},
	}
	searchMatches := make([]MessageSearchMatch, 0, len(markedTextByField))
	earlierNormalizedMarkedText := make(map[string]struct{}, len(markedTextByField))
	for _, markedText := range markedTextByField {
		normalizedMarkedText := strings.Join(strings.Fields(markedText.markedText), " ")
		if _, duplicatesEarlierField := earlierNormalizedMarkedText[normalizedMarkedText]; duplicatesEarlierField {
			continue
		}
		earlierNormalizedMarkedText[normalizedMarkedText] = struct{}{}
		if runs := ckstore.ParseFTS5MarkedText(markedText.markedText); len(runs) > 0 {
			searchMatches = append(searchMatches, MessageSearchMatch{Field: markedText.field, Runs: runs})
		}
	}
	return searchMatches
}

func removeFinalProviderMediaTypeFromMarkedMediaSearchText(
	markedMediaSearchText string,
	providerMediaType string,
) string {
	providerMediaType = strings.TrimSpace(providerMediaType)
	markedWords := strings.Fields(markedMediaSearchText)
	if providerMediaType == "" || len(markedWords) == 0 {
		return markedMediaSearchText
	}
	finalMarkedWord := markedWords[len(markedWords)-1]
	finalWordWithoutMatchMarkers := strings.ReplaceAll(
		strings.ReplaceAll(finalMarkedWord, "\ue000", ""),
		"\ue001",
		"",
	)
	if finalWordWithoutMatchMarkers != providerMediaType {
		return markedMediaSearchText
	}
	return strings.Join(markedWords[:len(markedWords)-1], " ")
}

func messageSnippetText(message Message) string {
	return strings.TrimSpace(strings.Join([]string{
		message.Text,
		message.MediaTitle,
		message.MetadataTitle,
		message.MetadataURL,
		message.ChatName,
		message.SenderName,
	}, " "))
}
