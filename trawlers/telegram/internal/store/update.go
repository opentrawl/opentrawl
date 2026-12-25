package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

type UpdateStats struct {
	Added   int64
	Updated int64
	Removed int64
}

func observedMessageChanges(ctx context.Context, tx *sql.Tx, messages []Message) (UpdateStats, []Message, error) {
	if len(messages) == 0 {
		return UpdateStats{}, nil, nil
	}
	// A full source import is cheaper as one sequential scan. Small partial
	// acquisitions (including Telegram history pages) must not rescan the
	// growing archive for every checkpoint.
	const queryBatchSize = 500
	if len(messages) > queryBatchSize {
		existing, err := updateMessagesQuery(ctx, tx, "", nil)
		if err != nil {
			return UpdateStats{}, nil, err
		}
		stats, changed := compareObservedMessages(existing, messages)
		return stats, changed, nil
	}
	existing := make(map[int64]Message, len(messages))
	for start := 0; start < len(messages); start += queryBatchSize {
		end := min(start+queryBatchSize, len(messages))
		placeholders := make([]string, 0, end-start)
		args := make([]any, 0, end-start)
		for _, message := range messages[start:end] {
			placeholders = append(placeholders, "?")
			args = append(args, message.SourcePK)
		}
		batch, err := updateMessagesQuery(ctx, tx,
			fmt.Sprintf(" where m.source_pk in (%s)", strings.Join(placeholders, ",")), args)
		if err != nil {
			return UpdateStats{}, nil, err
		}
		for sourcePK, message := range batch {
			existing[sourcePK] = message
		}
	}
	stats, changed := compareObservedMessages(existing, messages)
	return stats, changed, nil
}

func compareObservedMessages(existing map[int64]Message, messages []Message) (UpdateStats, []Message) {
	var stats UpdateStats
	changed := make([]Message, 0, len(messages))
	for _, message := range messages {
		existingMessage, ok := existing[message.SourcePK]
		if !ok {
			stats.Added++
			changed = append(changed, message)
		} else if updateMessageRecord(existingMessage) != updateMessageRecord(message) {
			stats.Updated++
			changed = append(changed, message)
		}
	}
	return stats, changed
}

// updateMessagesQuery leaves out the kind of the conversation, which an update
// does not compare and which costs a lookup for every message.
func updateMessagesQuery(ctx context.Context, tx *sql.Tx, where string, args []any) (map[int64]Message, error) {
	rows, err := tx.QueryContext(ctx, `select `+storedMessageColumns+`,'' from messages m`+where, args...)
	if err != nil {
		return nil, err
	}
	messages, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]Message, len(messages))
	for _, message := range messages {
		out[message.SourcePK] = message
	}
	return out, nil
}

type updateMessage struct {
	SourcePK      int64
	ChatJID       string
	ChatName      string
	MessageID     string
	SenderJID     string
	SenderName    string
	Timestamp     int64
	EditTime      int64
	FromMe        bool
	Text          string
	MessageType   string
	MediaType     string
	MediaTitle    string
	MediaPath     string
	MediaSize     int64
	MetadataType  string
	MetadataTitle string
	MetadataURL   string
	MetadataJSON  string
	TopicID       string
	ReplyToID     string
	ReplyToChat   string
	ThreadID      string
	ForwardJSON   string
	ReactionsJSON string
	Views         int
	Forwards      int
	RepliesCount  int
	Pinned        bool
}

func updateMessageRecord(message Message) updateMessage {
	return updateMessage{
		SourcePK:      message.SourcePK,
		ChatJID:       message.ChatJID,
		ChatName:      message.ChatName,
		MessageID:     message.MessageID,
		SenderJID:     message.SenderJID,
		SenderName:    message.SenderName,
		Timestamp:     unix(message.Timestamp),
		EditTime:      unix(message.EditTime),
		FromMe:        message.FromMe,
		Text:          message.Text,
		MessageType:   message.MessageType,
		MediaType:     message.MediaType,
		MediaTitle:    message.MediaTitle,
		MediaPath:     message.MediaPath,
		MediaSize:     message.MediaSize,
		MetadataType:  message.MetadataType,
		MetadataTitle: message.MetadataTitle,
		MetadataURL:   message.MetadataURL,
		MetadataJSON:  message.MetadataJSON,
		TopicID:       message.TopicID,
		ReplyToID:     message.ReplyToID,
		ReplyToChat:   message.ReplyToChat,
		ThreadID:      message.ThreadID,
		ForwardJSON:   message.ForwardJSON,
		ReactionsJSON: message.ReactionsJSON,
		Views:         message.Views,
		Forwards:      message.Forwards,
		RepliesCount:  message.RepliesCount,
		Pinned:        message.Pinned,
	}
}
