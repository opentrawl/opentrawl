package beeperstore

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

const beeperUnifiedIndexBatchSize = 5000

const beeperIndexedMessageFields = `
	m.message_id,
	m.chat_id,
	coalesce(nullif(m.network, ''), c.network, ''),
	coalesce(c.title, ''),
	coalesce(nullif(c.chat_type, ''), 'single'),
	m.sender_id,
	m.sender_name,
	m.is_sender,
	m.timestamp_unix,
	m.text,
	m.media_kind,
	m.media_title,
	m.media_transcript,
	m.links_summary
`

// ExportArchiveIndexChanges sends messages and the links of conversations to
// core index.db. It sends only new messages while the ones it sent before are
// unchanged. After an edit, a deletion or a changed name it sends everything, so
// that index.db forgets the old words.
func (s *BeeperArchiveStore) ExportArchiveIndexChanges(
	ctx context.Context,
	sinceOpaqueCursor string,
	emit func(*indexcontract.ArchiveIndexChangeBatch) error,
) error {
	var highestMessageRowID, chatCount int64
	if err := s.db.QueryRowContext(ctx, `
select (select coalesce(max(rowid), 0) from beeper_messages), (select count(*) from beeper_chats)
`).Scan(&highestMessageRowID, &chatCount); err != nil {
		return fmt.Errorf("read beeper index cursor state: %w", err)
	}

	previousHighestMessageRowID, previousChatCount, previousFingerprint, ok := parseBeeperIndexCursor(sinceOpaqueCursor)
	incremental := false
	messageFingerprint := ckstore.NewQueryRowsFingerprint()
	fingerprintedUpToMessageRowID := int64(0)
	if ok {
		if err := s.addIndexedMessagesToFingerprint(ctx, messageFingerprint, 0, previousHighestMessageRowID); err != nil {
			return err
		}
		fingerprintedUpToMessageRowID = previousHighestMessageRowID
		incremental = messageFingerprint.String() == previousFingerprint
	}
	if incremental && highestMessageRowID == previousHighestMessageRowID && chatCount == previousChatCount {
		return nil
	}
	if err := s.addIndexedMessagesToFingerprint(ctx, messageFingerprint, fingerprintedUpToMessageRowID, highestMessageRowID); err != nil {
		return err
	}
	nextCursor := fmt.Sprintf("beeper:%d:%d:%s", highestMessageRowID, chatCount, messageFingerprint)

	startRow := int64(0)
	if incremental {
		startRow = previousHighestMessageRowID
	}

	chatShortRefs, err := s.loadBeeperChatShortRefs(ctx)
	if err != nil {
		return err
	}
	participantsByChat, err := s.loadChatParticipantsMap(ctx)
	if err != nil {
		return err
	}

	rows, err := s.db.QueryContext(ctx, `
select `+beeperIndexedMessageFields+`
from beeper_messages m
left join beeper_chats c on c.chat_id = m.chat_id
where m.rowid > ? and m.is_hidden = 0 and trim(m.message_id) <> ''
order by m.rowid
`, startRow)
	if err != nil {
		return fmt.Errorf("read beeper messages for unified index: %w", err)
	}
	defer func() { _ = rows.Close() }()

	upserts := make([]*indexcontract.IndexedArchiveRecordUpsert, 0, beeperUnifiedIndexBatchSize)
	shortRefOnly := chatShortRefs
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
			upserts = make([]*indexcontract.IndexedArchiveRecordUpsert, 0, beeperUnifiedIndexBatchSize)
		}
		shortRefOnly = nil
		return nil
	}

	for rows.Next() {
		var messageID, chatID, network, chatTitle, chatType, senderID, senderName string
		var text, mediaKind, mediaTitle, mediaTranscript, linksSummary string
		var isSender int
		var tsUnix int64
		if err := rows.Scan(
			&messageID,
			&chatID,
			&network,
			&chatTitle,
			&chatType,
			&senderID,
			&senderName,
			&isSender,
			&tsUnix,
			&text,
			&mediaKind,
			&mediaTitle,
			&mediaTranscript,
			&linksSummary,
		); err != nil {
			return fmt.Errorf("scan beeper message for unified index: %w", err)
		}

		canonical := trawlkit.NewCanonicalArchiveRecordReference(BeeperMessageRef(messageID))
		bodyText := buildIndexBodyText(text, mediaTranscript, mediaTitle, mediaKind, linksSummary)
		if bodyText == "" {
			shortRefOnly = append(shortRefOnly, &indexcontract.ShortReferenceOnlyRegistrationEntry{
				StableRecordReference:   canonical,
				ResolvedRecordReference: canonical,
			})
			continue
		}

		role := indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_RECEIVED
		if isSender != 0 {
			role = indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_AUTHORED
		}

		displayContext := FormatNetworkChatDisplayTitle(network, chatTitle)
		participants := buildIndexedParticipants(isSender != 0, senderName, senderID, chatType, participantsByChat[chatID])

		var networkLabels []string
		if cleanNet := strings.TrimSpace(network); cleanNet != "" {
			networkLabels = []string{cleanNet}
		}

		upserts = append(upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordAnchor:                   trawlkit.NewRecordAnchorIdentifier(trawlkit.MatchAnchorID),
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_CHAT_MESSAGE,
			ObservedSourceRole:             role,
			ConversationOrThreadIdentifier: BeeperChatRef(chatID),
			DisplayContextTitle:            displayContext,
			OccurredUnixSeconds:            tsUnix,
			HasOccurredTime:                tsUnix > 0,
			HasTimeOfDay:                   true,
			BodyText:                       bodyText,
			MetadataText:                   strings.TrimSpace(network),
			Participants:                   participants,
			ObservedSourceLabels:           networkLabels,
			StatusLabels:                   networkLabels,
		})
		if len(upserts)+len(shortRefOnly) >= beeperUnifiedIndexBatchSize {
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

func (s *BeeperArchiveStore) loadBeeperChatShortRefs(ctx context.Context) ([]*indexcontract.ShortReferenceOnlyRegistrationEntry, error) {
	rows, err := s.db.QueryContext(ctx, `select chat_id from beeper_chats order by chat_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []*indexcontract.ShortReferenceOnlyRegistrationEntry
	for rows.Next() {
		var chatID string
		if err := rows.Scan(&chatID); err != nil {
			return nil, err
		}
		if ref := BeeperChatRef(chatID); ref != "" {
			canonical := trawlkit.NewCanonicalArchiveRecordReference(ref)
			out = append(out, &indexcontract.ShortReferenceOnlyRegistrationEntry{
				StableRecordReference:   canonical,
				ResolvedRecordReference: canonical,
			})
		}
	}
	return out, rows.Err()
}

func (s *BeeperArchiveStore) loadChatParticipantsMap(ctx context.Context) (map[string][]BeeperArchivedParticipant, error) {
	rows, err := s.db.QueryContext(ctx, `
select chat_id, user_id, full_name, username, phone_number, email, is_self
from beeper_chat_participants
where is_self = 0
`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	byChat := make(map[string][]BeeperArchivedParticipant)
	for rows.Next() {
		var participant BeeperArchivedParticipant
		var isSelf int
		if err := rows.Scan(
			&participant.ChatID,
			&participant.UserID,
			&participant.FullName,
			&participant.Username,
			&participant.PhoneNumber,
			&participant.Email,
			&isSelf,
		); err != nil {
			return nil, err
		}
		participant.IsSelf = isSelf != 0
		byChat[participant.ChatID] = append(byChat[participant.ChatID], participant)
	}
	return byChat, rows.Err()
}

func buildIndexBodyText(text string, transcript string, mediaTitle string, mediaKind string, linksSummary string) string {
	var parts []string
	if trimmed := strings.TrimSpace(text); trimmed != "" {
		parts = append(parts, trimmed)
	}
	if trimmed := strings.TrimSpace(transcript); trimmed != "" && !strings.Contains(text, trimmed) {
		parts = append(parts, trimmed)
	}
	if trimmed := strings.TrimSpace(linksSummary); trimmed != "" && !strings.Contains(text, trimmed) {
		parts = append(parts, trimmed)
	}
	if len(parts) == 0 {
		if trimmed := strings.TrimSpace(mediaTitle); trimmed != "" {
			parts = append(parts, trimmed)
		} else if trimmed := strings.TrimSpace(mediaKind); trimmed != "" {
			parts = append(parts, "["+trimmed+"]")
		}
	}
	return strings.Join(parts, "\n")
}

func buildIndexedParticipants(
	isSender bool,
	senderName string,
	senderID string,
	chatType string,
	chatParticipants []BeeperArchivedParticipant,
) []*indexcontract.ArchiveRecordParticipant {
	var out []*indexcontract.ArchiveRecordParticipant
	seen := make(map[string]struct{})
	add := func(displayName string, handle string, role string) {
		displayName = strings.TrimSpace(displayName)
		handle = strings.TrimSpace(handle)
		if displayName == "" && handle == "" {
			return
		}
		key := strings.ToLower(displayName + "\x00" + handle)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, &indexcontract.ArchiveRecordParticipant{
			DisplayName:     displayName,
			AddressOrHandle: handle,
			ParticipantRole: role,
		})
	}

	if isSender {
		add("me", "", "sender")
		if strings.EqualFold(chatType, "single") {
			for _, participant := range chatParticipants {
				name := firstNonEmptyTrimmed(participant.FullName, participant.Username, participant.PhoneNumber, participant.Email)
				handle := firstNonEmptyTrimmed(participant.Username, participant.PhoneNumber, participant.Email)
				if strings.EqualFold(name, handle) {
					handle = ""
				}
				add(name, handle, "recipient")
			}
		}
		return out
	}

	var senderHandle string
	for _, participant := range chatParticipants {
		if strings.EqualFold(strings.TrimSpace(participant.UserID), strings.TrimSpace(senderID)) {
			senderHandle = firstNonEmptyTrimmed(participant.Username, participant.PhoneNumber, participant.Email)
			if strings.TrimSpace(senderName) == "" {
				senderName = firstNonEmptyTrimmed(participant.FullName, senderHandle)
			}
			break
		}
	}
	if strings.EqualFold(strings.TrimSpace(senderName), senderHandle) {
		senderHandle = ""
	}
	add(senderName, senderHandle, "sender")
	return out
}

// addIndexedMessagesToFingerprint adds what the index gets of the messages: the
// messages, their conversations and the names of the people in them.
func (s *BeeperArchiveStore) addIndexedMessagesToFingerprint(ctx context.Context, fingerprint ckstore.QueryRowsFingerprint, afterMessageRowID, highestMessageRowID int64) error {
	if err := fingerprint.AddQueryRows(ctx, s.db, `
select `+beeperIndexedMessageFields+`,
	sender.full_name, sender.username, sender.phone_number, sender.email,
	recipient.full_name, recipient.username, recipient.phone_number, recipient.email
from beeper_messages m
left join beeper_chats c on c.chat_id = m.chat_id
left join beeper_chat_participants sender on sender.chat_id = m.chat_id and sender.user_id = m.sender_id
left join beeper_chat_participants recipient on m.is_sender = 1 and c.chat_type = 'single'
	and recipient.chat_id = m.chat_id and recipient.is_self = 0
where m.rowid > ? and m.rowid <= ? and m.is_hidden = 0
order by m.rowid, recipient.user_id
`, afterMessageRowID, highestMessageRowID); err != nil {
		return fmt.Errorf("read beeper messages for index cursor: %w", err)
	}
	return nil
}

func parseBeeperIndexCursor(cursor string) (highestMessageRowID, chatCount int64, fingerprint string, ok bool) {
	parts := strings.Split(cursor, ":")
	if len(parts) != 4 || parts[0] != "beeper" {
		return 0, 0, "", false
	}
	highestMessageRowID, rowErr := strconv.ParseInt(parts[1], 10, 64)
	chatCount, countErr := strconv.ParseInt(parts[2], 10, 64)
	return highestMessageRowID, chatCount, parts[3], rowErr == nil && countErr == nil
}
