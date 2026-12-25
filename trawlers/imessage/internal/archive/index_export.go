package archive

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	trawlstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

const (
	ownerSenderDisplayName     = "me"
	imessageIndexBatchSize     = 5000
	appleCoreDataEpochUnixSecs = int64(978307200)
	// attachmentPlaceholder stands in the message text where Messages shows an
	// attachment.
	attachmentPlaceholder = "\uFFFC"
)

// IndexedMessageHumanDisplayNames carries the names a person sees for
// archived conversations and senders, so index.db shows the same names as
// the iMessage conversation and message commands.
type IndexedMessageHumanDisplayNames struct {
	ConversationDisplayNameByChatRowID        map[int64]string
	SenderDisplayNameFromContactNameAndHandle func(contactDisplayName, handle string) string
}

// ExportArchiveIndexChanges sends messages, with the conversation key kept apart
// from its display name, and the links of conversations to core index.db. It
// sends only new messages while the names and the text of the messages it sent
// before are unchanged. After an edit, an unsent or deleted message or a changed
// name it sends everything, so that index.db forgets what is gone.
func (s *Store) ExportArchiveIndexChanges(
	ctx context.Context,
	sinceOpaqueCursor string,
	humanDisplayNames IndexedMessageHumanDisplayNames,
	emit func(*indexcontract.ArchiveIndexChangeBatch) error,
) error {
	var highestMessageRowID int64
	if err := s.store.DB().QueryRowContext(ctx, `select coalesce(max(source_rowid), 0) from messages`).Scan(&highestMessageRowID); err != nil {
		return fmt.Errorf("read highest imessage row for index cursor: %w", err)
	}
	displayNameFingerprint, err := trawlstore.FingerprintQueryRows(ctx, s.store.DB(),
		`select source_rowid, handle, display_name from handles order by source_rowid`,
		`select source_rowid, display_name, room_name, chat_identifier from chats order by source_rowid`,
		`select chat_rowid, handle_rowid from chat_participants order by chat_rowid, handle_rowid`,
	)
	if err != nil {
		return fmt.Errorf("read imessage display names for index cursor: %w", err)
	}
	previousHighestMessageRowID, previousDisplayNameFingerprint, previousMessageTextFingerprint, ok := parseIMessageCursor(sinceOpaqueCursor)
	incremental := false
	messageTextFingerprint := trawlstore.NewQueryRowsFingerprint()
	fingerprintedUpToMessageRowID := int64(0)
	if ok && previousDisplayNameFingerprint == displayNameFingerprint {
		if err := s.addMessageTextToFingerprint(ctx, messageTextFingerprint, 0, previousHighestMessageRowID); err != nil {
			return err
		}
		fingerprintedUpToMessageRowID = previousHighestMessageRowID
		incremental = messageTextFingerprint.String() == previousMessageTextFingerprint
	}
	if incremental && highestMessageRowID == previousHighestMessageRowID {
		return nil
	}
	if err := s.addMessageTextToFingerprint(ctx, messageTextFingerprint, fingerprintedUpToMessageRowID, highestMessageRowID); err != nil {
		return err
	}
	nextCursor := fmt.Sprintf("imessage:%d:%s:%s", highestMessageRowID, displayNameFingerprint, messageTextFingerprint)

	startMessageRowID := int64(0)
	var chatShortRefs []*indexcontract.ShortReferenceOnlyRegistrationEntry
	if incremental {
		startMessageRowID = previousHighestMessageRowID
	} else if chatShortRefs, err = s.loadIMessageChatShortRefs(ctx); err != nil {
		return err
	}

	rows, err := s.store.DB().QueryContext(ctx, `
		select m.source_rowid, m.date, coalesce(m.text, ''), m.is_from_me,
		       coalesce(nullif(h.display_name, ''), ''), coalesce(nullif(h.handle, ''), ''),
		       coalesce(ch.source_rowid, 0),
		       coalesce(nullif(ch.chat_identifier, ''), '')
		from messages m
		left join handles h on h.source_rowid = m.handle_rowid
		left join chat_messages cm on cm.message_rowid = m.source_rowid
		left join chats ch on ch.source_rowid = cm.chat_rowid
		where m.source_rowid > ?
		order by m.source_rowid, cm.chat_rowid
	`, startMessageRowID)
	if err != nil {
		return fmt.Errorf("read imessage messages for unified index: %w", err)
	}
	defer func() { _ = rows.Close() }()

	upserts := make([]*indexcontract.IndexedArchiveRecordUpsert, 0, imessageIndexBatchSize)
	shortRefOnly := chatShortRefs
	previousRowID := int64(0)
	firstBatch := true
	flush := func(isFinal bool) error {
		batch := &indexcontract.ArchiveIndexChangeBatch{
			Upserts:                     upserts,
			ShortReferenceOnlyEntries:   shortRefOnly,
			CompleteSnapshotReplacement: !incremental && firstBatch,
		}
		firstBatch = false
		if isFinal {
			batch.NextOpaqueCursor = nextCursor
		}
		if err := emit(batch); err != nil {
			return err
		}
		if isFinal {
			upserts = nil
		} else {
			upserts = make([]*indexcontract.IndexedArchiveRecordUpsert, 0, imessageIndexBatchSize)
		}
		shortRefOnly = nil
		return nil
	}

	for rows.Next() {
		var rowID, rawDate, chatRowID int64
		var isFromMe int
		var text, senderContactName, senderHandle, chatIdent string
		if err := rows.Scan(
			&rowID, &rawDate, &text, &isFromMe,
			&senderContactName, &senderHandle,
			&chatRowID, &chatIdent,
		); err != nil {
			return fmt.Errorf("scan imessage row for unified index: %w", err)
		}
		if rowID == previousRowID {
			continue // the same message in a second conversation
		}
		previousRowID = rowID

		canonical := trawlkit.NewCanonicalArchiveRecordReference(MessageRef(strconv.FormatInt(rowID, 10)))
		text = strings.TrimSpace(strings.ReplaceAll(text, attachmentPlaceholder, ""))
		if text == "" {
			shortRefOnly = append(shortRefOnly, &indexcontract.ShortReferenceOnlyRegistrationEntry{
				StableRecordReference:   canonical,
				ResolvedRecordReference: canonical,
			})
			continue
		}
		occUnix, hasTime := decodeAppleIMessageDate(rawDate)
		convKey := opaqueIMessageConversationID(chatIdent, chatRowID, senderHandle, rowID)
		senderDisplayName := ""
		if senderContactName != "" || senderHandle != "" {
			senderDisplayName = humanDisplayNames.SenderDisplayNameFromContactNameAndHandle(senderContactName, senderHandle)
		}
		conversationDisplayName := humanDisplayNames.ConversationDisplayNameByChatRowID[chatRowID]
		if chatRowID == 0 && isFromMe == 0 {
			conversationDisplayName = senderDisplayName
		}
		role := indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_RECEIVED
		if isFromMe != 0 {
			role = indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_AUTHORED
		}
		var participants []*indexcontract.ArchiveRecordParticipant
		switch {
		case isFromMe != 0:
			participants = []*indexcontract.ArchiveRecordParticipant{{
				DisplayName:     ownerSenderDisplayName,
				ParticipantRole: "sender",
			}}
		case senderDisplayName != "" || senderHandle != "":
			participants = []*indexcontract.ArchiveRecordParticipant{{
				DisplayName:     senderDisplayName,
				AddressOrHandle: senderHandle,
				ParticipantRole: "sender",
			}}
		}
		upserts = append(upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_CHAT_MESSAGE,
			ObservedSourceRole:             role,
			ConversationOrThreadIdentifier: convKey,
			DisplayContextTitle:            conversationDisplayName,
			OccurredUnixSeconds:            occUnix,
			HasOccurredTime:                hasTime,
			HasTimeOfDay:                   true,
			BodyText:                       text,
			Participants:                   participants,
		})
		if len(upserts)+len(shortRefOnly) >= imessageIndexBatchSize {
			if err := flush(false); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return flush(true)
}

func (s *Store) addMessageTextToFingerprint(ctx context.Context, fingerprint trawlstore.QueryRowsFingerprint, afterMessageRowID, highestMessageRowID int64) error {
	if err := fingerprint.AddQueryRows(ctx, s.store.DB(),
		`select source_rowid, text from messages where source_rowid > ? and source_rowid <= ? order by source_rowid`,
		afterMessageRowID, highestMessageRowID); err != nil {
		return fmt.Errorf("read imessage text for index cursor: %w", err)
	}
	return nil
}

func (s *Store) loadIMessageChatShortRefs(ctx context.Context) ([]*indexcontract.ShortReferenceOnlyRegistrationEntry, error) {
	rows, err := s.store.DB().QueryContext(ctx, `select source_rowid from chats order by source_rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*indexcontract.ShortReferenceOnlyRegistrationEntry
	for rows.Next() {
		var rowID int64
		if err := rows.Scan(&rowID); err != nil {
			return nil, err
		}
		ref := trawlkit.NewCanonicalArchiveRecordReference(ChatRef(strconv.FormatInt(rowID, 10)))
		out = append(out, &indexcontract.ShortReferenceOnlyRegistrationEntry{
			StableRecordReference:   ref,
			ResolvedRecordReference: ref,
		})
	}
	return out, rows.Err()
}

func parseIMessageCursor(cursor string) (highestMessageRowID int64, displayNameFingerprint, messageTextFingerprint string, ok bool) {
	parts := strings.Split(cursor, ":")
	if len(parts) != 4 || parts[0] != "imessage" {
		return 0, "", "", false
	}
	highestMessageRowID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, "", "", false
	}
	return highestMessageRowID, parts[2], parts[3], true
}

func decodeAppleIMessageDate(rawDate int64) (int64, bool) {
	switch {
	case rawDate > 1_000_000_000_000:
		return rawDate/1_000_000_000 + appleCoreDataEpochUnixSecs, true
	case rawDate > 0:
		return rawDate + appleCoreDataEpochUnixSecs, true
	default:
		return 0, false
	}
}

func opaqueIMessageConversationID(chatIdent string, chatRowID int64, senderHandle string, msgRowID int64) string {
	if chatIdent != "" {
		return "imessage:chat/" + chatIdent
	}
	if chatRowID > 0 {
		return "imessage:chat_row/" + strconv.FormatInt(chatRowID, 10)
	}
	if senderHandle != "" {
		return "imessage:handle/" + senderHandle
	}
	return "imessage:msg/" + strconv.FormatInt(msgRowID, 10)
}
