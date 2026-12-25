package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

func (s *Store) MessagesAndTotalCount(ctx context.Context, filter MessageFilter) ([]Message, int, error) {
	whoCandidateRecords, err := s.whoCandidateRecords(ctx)
	if err != nil {
		return nil, 0, err
	}
	filter = resolveMessageFilterSenderFromWhoCandidateRecords(filter, whoCandidateRecords)
	if filter.Limit <= 0 {
		filter.Limit = -1
	}
	query, args := messageListQuery(filter)
	messages, err := scanMessages(ctx, s.db, query, args...)
	if err != nil {
		return nil, 0, err
	}
	total, err := s.countMessagesWithResolvedFilter(ctx, filter)
	if err != nil {
		return nil, 0, err
	}
	canonicalWhatsAppMessageDisplayNamesFromWhoCandidateRecords(whoCandidateRecords).applyToMessages(messages)
	return messages, total, nil
}

func (s *Store) countMessagesWithResolvedFilter(ctx context.Context, filter MessageFilter) (int, error) {
	query := "select count(*) from messages where 1=1"
	query, args := applyMessageFilters(query, nil, filter, false)
	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func messageListQuery(filter MessageFilter) (string, []any) {
	query, args := applyMessageFilters("select "+messageSelectColumns+" from messages where 1=1", nil, filter, false)
	return query + " order by ts desc, source_pk desc limit ?", append(args, filter.Limit)
}

func (s *Store) Search(ctx context.Context, filter MessageFilter) ([]Message, error) {
	hasQuery := strings.TrimSpace(filter.Query) != ""
	if !hasQuery && !filterAllowsEmptyQuery(filter) {
		return nil, errors.New("search query required")
	}
	var err error
	filter, err = s.resolveMessageFilterWho(ctx, filter)
	if err != nil {
		return nil, err
	}
	if filter.Limit <= 0 {
		filter.Limit = -1
	}
	if !hasQuery {
		query := `select m.source_pk, m.chat_jid, m.chat_name, m.msg_id, m.sender_jid, m.sender_name, m.ts, m.from_me, m.text, m.raw_type, m.message_type, m.media_type, m.media_title, m.media_path, m.media_url, m.media_size, coalesce(ch.kind, ''), '', ''
from messages m left join chats ch on ch.jid = m.chat_jid where 1=1`
		var args []any
		query += " and not (" + providerNativeSystemMetadataMessageSQLPredicate + ")"
		query, args = applyMessageFilters(query, args, filter, true)
		query += " order by m.ts desc, m.source_pk desc limit ?"
		args = append(args, filter.Limit)
		messages, err := scanSearchMessages(ctx, s.db, query, args...)
		if err != nil {
			return nil, err
		}
		return s.withCanonicalWhatsAppMessageDisplayNames(ctx, messages)
	}
	ftsQuery, err := ckstore.FTS5TermsInTextAndMediaColumns(filter.Query)
	if err != nil {
		return nil, err
	}
	query := `select m.source_pk, m.chat_jid, m.chat_name, m.msg_id, m.sender_jid, m.sender_name, m.ts, m.from_me, m.text, m.raw_type, m.message_type, m.media_type, m.media_title, m.media_path, m.media_url, m.media_size, coalesce(ch.kind, ''),
` + ckstore.FTS5MarkedSearchResultSnippetSQLExpression("messages_fts", 0) + `,
` + ckstore.FTS5MarkedSearchResultSnippetSQLExpression("messages_fts", 3) + `
from messages_fts f join messages m on m.rowid=f.rowid left join chats ch on ch.jid = m.chat_jid where messages_fts match ?`
	args := []any{ftsQuery}
	query += " and not (" + providerNativeSystemMetadataMessageSQLPredicate + ")"
	query, args = applyMessageFilters(query, args, filter, true)
	query += " order by m.ts desc, m.source_pk desc limit ?"
	args = append(args, filter.Limit)
	messages, err := scanSearchMessages(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	return s.withCanonicalWhatsAppMessageDisplayNames(ctx, messages)
}

func scanSearchMessages(ctx context.Context, db *sql.DB, query string, args ...any) ([]Message, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var messages []Message
	for rows.Next() {
		var message Message
		var timestamp int64
		var fromMe int
		var messageTextMatch, mediaMatch string
		if err := rows.Scan(
			&message.SourcePK,
			&message.ChatJID,
			&message.ChatName,
			&message.MessageID,
			&message.SenderJID,
			&message.SenderName,
			&timestamp,
			&fromMe,
			&message.Text,
			&message.RawType,
			&message.MessageType,
			&message.MediaType,
			&message.MediaTitle,
			&message.MediaPath,
			&message.MediaURL,
			&message.MediaSize,
			&message.ChatKind,
			&messageTextMatch,
			&mediaMatch,
		); err != nil {
			return nil, err
		}
		message.Timestamp = fromUnix(timestamp)
		message.FromMe = fromMe != 0
		message.SearchMatches = messageSearchMatchesFromMarkedText(
			messageTextMatch,
			mediaMatch,
		)
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func messageSearchMatchesFromMarkedText(
	messageTextMatch string,
	mediaMatch string,
) []MessageSearchMatch {
	markedTextByField := []struct {
		field      string
		markedText string
	}{
		{field: "Message", markedText: messageTextMatch},
		{field: "Media", markedText: mediaMatch},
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

func (s *Store) SearchCount(ctx context.Context, filter MessageFilter) (int, error) {
	hasQuery := strings.TrimSpace(filter.Query) != ""
	if !hasQuery && !filterAllowsEmptyQuery(filter) {
		return 0, errors.New("search query required")
	}
	var err error
	filter, err = s.resolveMessageFilterWho(ctx, filter)
	if err != nil {
		return 0, err
	}
	if !hasQuery {
		query := "select count(*) from messages m where 1=1"
		var args []any
		query += " and not (" + providerNativeSystemMetadataMessageSQLPredicate + ")"
		query, args = applyMessageFilters(query, args, filter, true)
		var total int
		if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
			return 0, err
		}
		return total, nil
	}
	ftsQuery, err := ckstore.FTS5TermsInTextAndMediaColumns(filter.Query)
	if err != nil {
		return 0, err
	}
	query := `select count(*) from messages_fts f join messages m on m.rowid=f.rowid where messages_fts match ?`
	args := []any{ftsQuery}
	query += " and not (" + providerNativeSystemMetadataMessageSQLPredicate + ")"
	query, args = applyMessageFilters(query, args, filter, true)
	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func filterAllowsEmptyQuery(filter MessageFilter) bool {
	return filter.PersonFilter != nil || filter.After != nil || filter.Before != nil
}

func resolveMessageFilterSenderFromWhoCandidateRecords(filter MessageFilter, records []whoCandidateRecord) MessageFilter {
	if normalizeWhoIdentity(filter.Sender) == "" || filter.SenderParticipantKeys != nil {
		return filter
	}
	filter.Sender = normalizeWhoIdentity(filter.Sender)
	resolution := resolveWhoFromCandidateRecords(records, filter.Sender)
	filter.SenderParticipantKeys = participantKeysFromMessageFilterWhoResolution(filter.Sender, resolution)
	return filter
}

func (s *Store) resolveMessageFilterWho(ctx context.Context, filter MessageFilter) (MessageFilter, error) {
	if filter.PersonFilter == nil {
		return filter, nil
	}
	participantKeys, err := s.resolveExactPersonFilterParticipantKeys(ctx, filter.PersonFilter.ExactPersonFilterIdentifiers)
	if err != nil {
		return MessageFilter{}, err
	}
	filter.ResolvedPersonFilterParticipantKeys = participantKeys
	return filter, nil
}

func participantKeysFromMessageFilterWhoResolution(identity string, resolution WhoResolution) []string {
	var exactDisplayNameCandidate *WhoCandidate
	for candidateIndex := range resolution.Candidates {
		candidate := &resolution.Candidates[candidateIndex]
		if strings.EqualFold(normalizeWhoIdentity(candidate.Who), identity) {
			if exactDisplayNameCandidate != nil {
				exactDisplayNameCandidate = nil
				break
			}
			exactDisplayNameCandidate = candidate
		}
	}
	if exactDisplayNameCandidate != nil {
		return []string{exactDisplayNameCandidate.ParticipantKey}
	}
	if len(resolution.Candidates) != 1 || resolution.OnlyCloseSpellingMatch() {
		return []string{}
	}
	return resolution.ParticipantKeys
}

func applyMessageFilters(query string, args []any, filter MessageFilter, joined bool) (string, []any) {
	prefix := ""
	if joined {
		prefix = "m."
	}
	if strings.TrimSpace(filter.ChatJID) != "" {
		query += " and " + prefix + "chat_jid = ?"
		args = append(args, filter.ChatJID)
	}
	if filter.SenderParticipantKeys != nil {
		if len(filter.SenderParticipantKeys) == 0 {
			query += " and 0=1"
		} else {
			query += " and exists (select 1 from (" + whoMessageSenderParticipantKeysQuery(prefix) + ") where participant_key in (" + queryPlaceholders(len(filter.SenderParticipantKeys)) + "))"
			for _, key := range filter.SenderParticipantKeys {
				args = append(args, key)
			}
		}
	}
	if filter.After != nil {
		query += " and " + prefix + "ts >= ?"
		args = append(args, unix(*filter.After))
	}
	if filter.Before != nil {
		query += " and " + prefix + "ts > 0 and " + prefix + "ts <= ?"
		args = append(args, unix(*filter.Before))
	}
	if filter.FromMe != nil {
		query += " and " + prefix + "from_me = ?"
		args = append(args, boolInt(*filter.FromMe))
	}
	if filter.HasMedia {
		query += " and (" + prefix + "media_type <> '' or " + prefix + "media_path <> '' or " + prefix + "media_url <> '')"
	}
	if filter.ResolvedPersonFilterParticipantKeys != nil {
		if len(filter.ResolvedPersonFilterParticipantKeys) == 0 {
			query += " and 0=1"
		} else {
			query += " and " + prefix + "source_pk in (" + whatsappMessagesInvolvingPersonQuery(whatsappParticipantKeysValuesQuery(filter.ResolvedPersonFilterParticipantKeys)) + " select source_pk from messages_involving_person)"
			for _, key := range filter.ResolvedPersonFilterParticipantKeys {
				args = append(args, key)
			}
		}
	}
	return query, args
}

func queryPlaceholders(count int) string {
	if count <= 0 {
		return ""
	}
	placeholders := make([]string, count)
	for i := range placeholders {
		placeholders[i] = "?"
	}
	return strings.Join(placeholders, ",")
}

func scanMessages(ctx context.Context, db *sql.DB, query string, args ...any) ([]Message, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Message
	for rows.Next() {
		m, err := scanMessageRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func scanMessageRow(rows *sql.Rows) (Message, error) {
	var m Message
	var ts int64
	var fromMe int
	if err := rows.Scan(&m.SourcePK, &m.ChatJID, &m.ChatName, &m.MessageID, &m.SenderJID, &m.SenderName, &ts, &fromMe, &m.Text, &m.RawType, &m.MessageType, &m.MediaType, &m.MediaTitle, &m.MediaPath, &m.MediaURL, &m.MediaSize, &m.ChatKind); err != nil {
		return Message{}, err
	}
	m.Timestamp = fromUnix(ts)
	m.FromMe = fromMe != 0
	return m, nil
}
