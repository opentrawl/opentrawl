package archive

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/state"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

var (
	ErrChatNotFound    = errors.New("chat not found")
	ErrMessageNotFound = errors.New("message not found")
)

func (s *Store) Status(ctx context.Context) (Status, error) {
	db := s.store.DB()
	var status Status
	lastUpdate, updated, err := state.New(db).Get(ctx, updateSource, updateEntityType, stateLastUpdateAt)
	if err != nil {
		return Status{}, err
	}
	if updated {
		if status.LastUpdateAt, err = time.Parse(time.RFC3339, lastUpdate.Value); err != nil {
			return Status{}, err
		}
	}
	if status.Chats, err = countTable(ctx, db, "chats"); err != nil {
		return Status{}, err
	}
	if status.Messages, err = countTable(ctx, db, "messages"); err != nil {
		return Status{}, err
	}
	if status.Messages > 0 {
		if err := db.QueryRowContext(ctx, messageAvailableThroughConversationCommandsSQL).Scan(
			&status.ArchiveContainsMessageAvailableThroughConversationCommands,
		); err != nil {
			return Status{}, err
		}
	}
	if err := db.QueryRowContext(ctx, latestMessageDateSQL).Scan(&status.LatestMessageDate); err != nil {
		return Status{}, err
	}
	return status, nil
}

func (s *Store) MessagesInTimeRange(ctx context.Context, chatID string, after, before time.Time, limit int, asc bool) ([]MessageRow, error) {
	clauses := []string{}
	args := []any{}
	if strings.TrimSpace(chatID) != "" {
		id, err := parseID(chatID, "chat")
		if err != nil {
			return nil, err
		}
		clauses = append(clauses, "cm.chat_rowid = ?")
		args = append(args, id)
	}
	if !after.IsZero() {
		clauses = append(clauses, "m.date >= ?")
		args = append(args, AppleDateFromTime(after))
	}
	if !before.IsZero() {
		clauses = append(clauses, "m.date <= ?")
		args = append(args, AppleDateFromTime(before))
	}
	messageChatFilterSQLClause := ""
	if len(clauses) > 0 {
		messageChatFilterSQLClause = "where " + strings.Join(clauses, " and ")
	}
	order := "desc"
	tie := "desc"
	if asc {
		order = "asc"
		tie = "asc"
	}
	limitClause := ""
	if limit > 0 {
		limitClause = "limit ?"
		args = append(args, limit)
	}
	rows, err := s.store.DB().QueryContext(ctx, messagesQuery(order, tie, messageChatFilterSQLClause, limitClause), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanMessages(rows)
}

func (s *Store) CountMessagesInTimeRange(ctx context.Context, chatID string, after, before time.Time) (int64, error) {
	clauses := []string{}
	args := []any{}
	if strings.TrimSpace(chatID) != "" {
		id, err := parseID(chatID, "chat")
		if err != nil {
			return 0, err
		}
		clauses = append(clauses, "cm.chat_rowid = ?")
		args = append(args, id)
	}
	if !after.IsZero() {
		clauses = append(clauses, "m.date >= ?")
		args = append(args, AppleDateFromTime(after))
	}
	if !before.IsZero() {
		clauses = append(clauses, "m.date <= ?")
		args = append(args, AppleDateFromTime(before))
	}
	messageChatFilterSQLClause := ""
	if len(clauses) > 0 {
		messageChatFilterSQLClause = "where " + strings.Join(clauses, " and ")
	}
	var count int64
	err := s.store.DB().QueryRowContext(ctx, countMessagesQuery(messageChatFilterSQLClause), args...).Scan(&count)
	return count, err
}

func (s *Store) OpenMessage(ctx context.Context, messageID string, contextLimit int) (MessageContext, error) {
	id, err := parseID(messageID, "message")
	if err != nil {
		return MessageContext{}, err
	}
	targetRows, err := s.messageRows(ctx, openMessageSQL, id)
	if err != nil {
		return MessageContext{}, err
	}
	if len(targetRows) == 0 {
		return MessageContext{}, ErrMessageNotFound
	}
	target := targetRows[0]
	out := MessageContext{Message: target.MessageRow, MessagesNewestFirst: []MessageRow{target.MessageRow}}
	if target.ChatID == "" {
		return out, nil
	}
	chat, err := s.Chat(ctx, target.ChatID)
	if err != nil {
		return MessageContext{}, err
	}
	out.Chat = chat
	chatID, err := parseID(target.ChatID, "chat")
	if err != nil {
		return MessageContext{}, err
	}
	window, err := ckstore.ReadSurroundingMessageContextWindow(
		ctx,
		target,
		contextLimit,
		func(ctx context.Context, limit int) ([]messageScanRow, error) {
			return s.messageRows(ctx, openBeforeSQL, chatID, target.rawDate, target.rawDate, id, limit)
		},
		func(ctx context.Context, limit int) ([]messageScanRow, error) {
			return s.messageRows(ctx, openAfterSQL, chatID, target.rawDate, target.rawDate, id, limit)
		},
	)
	if err != nil {
		return MessageContext{}, err
	}
	out.BeforeTruncated = window.BeforeTruncated
	out.AfterTruncated = window.AfterTruncated
	out.MessagesNewestFirst = plainMessages(window.MessagesNewestFirst())
	return out, nil
}

func (s *Store) SearchPage(ctx context.Context, query string, options SearchOptions) (SearchPage, error) {
	query = strings.TrimSpace(query)
	if query == "" && !hasSearchFilter(options) {
		return SearchPage{}, errors.New("search query is required")
	}
	items, err := s.searchResults(ctx, query, options)
	if err != nil {
		return SearchPage{}, err
	}
	total, err := s.countSearch(ctx, query, options)
	if err != nil {
		return SearchPage{}, err
	}
	return SearchPage{Items: items, Total: total}, nil
}

func (s *Store) searchResults(ctx context.Context, query string, options SearchOptions) ([]SearchResult, error) {
	limitClause := ""
	args := searchArgs(query, options)
	if options.Limit > 0 {
		limitClause = "limit ?"
		args = append(args, options.Limit)
	}
	rows, err := s.store.DB().QueryContext(ctx, searchQuery(limitClause, query, options), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []SearchResult{}
	for rows.Next() {
		var messageID, chatIDValue int64
		var fromMe, hasAttachments int
		var senderHandle, senderDisplayName, chatDisplayName string
		var result SearchResult
		var rawDate int64
		if err := rows.Scan(&messageID, &chatIDValue, &result.ChatTitle, &result.ChatKind, &result.ChatParticipantCount, &senderHandle, &senderDisplayName, &rawDate, &fromMe, &hasAttachments, &result.Text, &chatDisplayName, &result.Snippet); err != nil {
			return nil, err
		}
		result.MessageID = strconv.FormatInt(messageID, 10)
		if chatIDValue != 0 {
			result.ChatID = strconv.FormatInt(chatIDValue, 10)
		}
		result.Time = AppleDateTime(rawDate)
		result.FromMe = fromMe != 0
		result.HasAttachments = hasAttachments != 0
		result.SenderLabel = senderLabel(result.FromMe, senderDisplayName, senderHandle, chatDisplayName, result.ChatParticipantCount)
		result.MatchingTextRuns = ckstore.ParseFTS5MarkedText(result.Snippet)
		result.Snippet = ckstore.FTS5Snippet(result.Text, query)
		out = append(out, result)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].ChatID == "" {
			continue
		}
		conversationParticipantIdentities, err := readConversationParticipantIdentities(
			ctx,
			s.store.DB(),
			out[i].ChatID,
		)
		if err != nil {
			return nil, err
		}
		out[i].ChatConversationParticipantIdentities = conversationParticipantIdentities
	}
	return out, nil
}

func (s *Store) countSearch(ctx context.Context, query string, options SearchOptions) (int64, error) {
	query = strings.TrimSpace(query)
	if query == "" && !hasSearchFilter(options) {
		return 0, errors.New("search query is required")
	}
	var count int64
	err := s.store.DB().QueryRowContext(ctx, countSearchQuery(query, options), searchArgs(query, options)...).Scan(&count)
	return count, err
}

func searchArgs(query string, options SearchOptions) []any {
	who := candidateSearchWho(options.Who)
	args := whoFilterArgs(who)
	if strings.TrimSpace(query) != "" {
		args = append(args, ftsQuery(query))
	}
	if options.HasAfter {
		args = append(args, options.After)
	}
	if options.HasBefore {
		args = append(args, options.Before)
	}
	return args
}

func hasSearchFilter(options SearchOptions) bool {
	return options.Who != nil || options.HasAfter || options.HasBefore
}

type messageScanRow struct {
	MessageRow
	rawDate int64
}

func (s *Store) messageRows(ctx context.Context, query string, args ...any) ([]messageScanRow, error) {
	rows, err := s.store.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanMessageRows(rows)
}

func plainMessages(rows []messageScanRow) []MessageRow {
	out := make([]MessageRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.MessageRow)
	}
	return out
}

func scanMessages(rows *sql.Rows) ([]MessageRow, error) {
	scanned, err := scanMessageRows(rows)
	if err != nil {
		return nil, err
	}
	return plainMessages(scanned), nil
}

func scanMessageRows(rows *sql.Rows) ([]messageScanRow, error) {
	out := []messageScanRow{}
	for rows.Next() {
		var row messageScanRow
		var messageID, chatID int64
		var participantCount int64
		var fromMe, hasAttachments int
		var senderHandle, senderDisplayName, chatDisplayName string
		if err := rows.Scan(&messageID, &chatID, &senderHandle, &senderDisplayName, &row.rawDate, &fromMe, &row.Text, &hasAttachments, &chatDisplayName, &participantCount); err != nil {
			return nil, err
		}
		row.MessageID = strconv.FormatInt(messageID, 10)
		if chatID != 0 {
			row.ChatID = strconv.FormatInt(chatID, 10)
		}
		row.Time = AppleDateTime(row.rawDate)
		row.FromMe = fromMe != 0
		row.HasAttachments = hasAttachments != 0
		row.SenderLabel = senderLabel(row.FromMe, senderDisplayName, senderHandle, chatDisplayName, participantCount)
		out = append(out, row)
	}
	return out, rows.Err()
}

func senderLabel(fromMe bool, displayName, handle, chatDisplayName string, participantCount int64) string {
	if fromMe {
		return "me"
	}
	if display := strings.TrimSpace(displayName); display != "" {
		return display
	}
	if participantCount <= 1 {
		if display := strings.TrimSpace(chatDisplayName); display != "" {
			return display
		}
	}
	if handle = strings.TrimSpace(handle); handle != "" {
		return handle
	}
	return "them"
}
