package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

const whatsappIndexBatchSize = 5000

// IndexedMessageProjection turns one archived message, with the names a
// person sees already applied, into its index.db record. It returns nil for a
// message without searchable text.
type IndexedMessageProjection func(Message) *indexcontract.IndexedArchiveRecordUpsert

// ExportArchiveIndexChanges sends messages and the links of conversations to
// core index.db. It sends only new messages while the names and the messages it
// sent before are unchanged. After a deleted or changed message or name it
// sends everything, so that index.db forgets what is gone.
func (s *Store) ExportArchiveIndexChanges(
	ctx context.Context,
	sinceOpaqueCursor string,
	projectIndexedMessage IndexedMessageProjection,
	emit func(*indexcontract.ArchiveIndexChangeBatch) error,
) error {
	var highestSourcePK int64
	if err := s.db.QueryRowContext(ctx, `select coalesce(max(source_pk), 0) from messages`).Scan(&highestSourcePK); err != nil {
		return fmt.Errorf("read newest whatsapp message for index cursor: %w", err)
	}
	displayNameFingerprint, err := ckstore.FingerprintQueryRows(ctx, s.db,
		`select jid, phone, full_name, first_name, last_name, business_name, username, lid from contacts order by jid`,
		`select jid, kind, name from chats order by jid`,
		`select group_jid, user_jid, contact_name, is_active from group_participants order by group_jid, user_jid`,
	)
	if err != nil {
		return fmt.Errorf("read whatsapp display names for index cursor: %w", err)
	}
	previousHighestSourcePK, previousDisplayNameFingerprint, previousMessageFingerprint, ok := parseWhatsAppCursor(sinceOpaqueCursor)
	incremental := false
	messageFingerprint := ckstore.NewQueryRowsFingerprint()
	fingerprintedUpToSourcePK := int64(0)
	if ok && previousDisplayNameFingerprint == displayNameFingerprint {
		if err := s.addIndexedMessagesToFingerprint(ctx, messageFingerprint, 0, previousHighestSourcePK); err != nil {
			return err
		}
		fingerprintedUpToSourcePK = previousHighestSourcePK
		incremental = messageFingerprint.String() == previousMessageFingerprint
	}
	if incremental && highestSourcePK == previousHighestSourcePK {
		return nil
	}
	if err := s.addIndexedMessagesToFingerprint(ctx, messageFingerprint, fingerprintedUpToSourcePK, highestSourcePK); err != nil {
		return err
	}
	nextCursor := fmt.Sprintf("whatsapp:%d:%s:%s", highestSourcePK, displayNameFingerprint, messageFingerprint)

	startSourcePK := int64(0)
	var chatShortRefs []*indexcontract.ShortReferenceOnlyRegistrationEntry
	if incremental {
		startSourcePK = previousHighestSourcePK
	} else if chatShortRefs, err = s.loadWhatsAppChatShortRefs(ctx); err != nil {
		return err
	}

	humanDisplayNames, err := s.canonicalWhatsAppMessageDisplayNames(ctx)
	if err != nil {
		return fmt.Errorf("read whatsapp display names for unified index: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `select `+messageSelectColumns+`
		from messages
		where source_pk > ?
		order by source_pk
	`, startSourcePK)
	if err != nil {
		return fmt.Errorf("read whatsapp messages for unified index: %w", err)
	}
	defer func() { _ = rows.Close() }()

	upserts := make([]*indexcontract.IndexedArchiveRecordUpsert, 0, whatsappIndexBatchSize)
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
			upserts = make([]*indexcontract.IndexedArchiveRecordUpsert, 0, whatsappIndexBatchSize)
		}
		shortRefOnly = nil
		return nil
	}

	for rows.Next() {
		archivedMessage, err := scanMessageRow(rows)
		if err != nil {
			return fmt.Errorf("scan whatsapp message for unified index: %w", err)
		}
		namedMessages := []Message{archivedMessage}
		humanDisplayNames.applyToMessages(namedMessages)
		archivedMessage = namedMessages[0]
		if upsert := projectIndexedMessage(archivedMessage); upsert != nil {
			upserts = append(upserts, upsert)
		} else {
			canonical := trawlkit.NewCanonicalArchiveRecordReference(MessageRefPrefix + archivedMessage.MessageID)
			shortRefOnly = append(shortRefOnly, &indexcontract.ShortReferenceOnlyRegistrationEntry{
				StableRecordReference:   canonical,
				ResolvedRecordReference: canonical,
			})
		}
		if len(upserts)+len(shortRefOnly) >= whatsappIndexBatchSize {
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

func (s *Store) loadWhatsAppChatShortRefs(ctx context.Context) ([]*indexcontract.ShortReferenceOnlyRegistrationEntry, error) {
	rows, err := s.db.QueryContext(ctx, `select jid from chats order by jid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*indexcontract.ShortReferenceOnlyRegistrationEntry
	for rows.Next() {
		var jid string
		if err := rows.Scan(&jid); err != nil {
			return nil, err
		}
		if ref := ChatRef(jid); ref != "" {
			c := trawlkit.NewCanonicalArchiveRecordReference(ref)
			out = append(out, &indexcontract.ShortReferenceOnlyRegistrationEntry{
				StableRecordReference:   c,
				ResolvedRecordReference: c,
			})
		}
	}
	return out, rows.Err()
}

// addIndexedMessagesToFingerprint adds what the index gets of the messages. A
// downloaded file changes the path and size of its media, but not that there is
// media.
func (s *Store) addIndexedMessagesToFingerprint(ctx context.Context, fingerprint ckstore.QueryRowsFingerprint, afterSourcePK, highestSourcePK int64) error {
	if err := fingerprint.AddQueryRows(ctx, s.db, `
select source_pk, chat_jid, chat_name, msg_id, sender_jid, sender_name, ts, from_me, text, raw_type, message_type, media_type, media_title,
	media_path <> '' or media_url <> '' or media_size > 0
from messages where source_pk > ? and source_pk <= ? order by source_pk`, afterSourcePK, highestSourcePK); err != nil {
		return fmt.Errorf("read whatsapp messages for index cursor: %w", err)
	}
	return nil
}

func parseWhatsAppCursor(cursor string) (highestSourcePK int64, displayNameFingerprint, messageFingerprint string, ok bool) {
	parts := strings.Split(cursor, ":")
	if len(parts) != 4 || parts[0] != "whatsapp" {
		return 0, "", "", false
	}
	highestSourcePK, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, "", "", false
	}
	return highestSourcePK, parts[2], parts[3], true
}
