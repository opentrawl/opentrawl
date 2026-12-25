package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/archivetime"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

const twitterIndexBatchSize = 5000

// IndexedDirectMessageNames are the names a person sees for one X direct
// message: its conversation and its sender.
type IndexedDirectMessageNames struct {
	ConversationDisplayName string
	SenderDisplayName       string
}

// ExportArchiveIndexChanges streams tweets (with observed tweet_roles) and X
// direct messages incrementally into core index.db.
func (s *Store) ExportArchiveIndexChanges(
	ctx context.Context,
	sinceOpaqueCursor string,
	nameDirectMessage func(DirectMessage) IndexedDirectMessageNames,
	emit func(*indexcontract.ArchiveIndexChangeBatch) error,
) error {
	previousPosition, hasPreviousPosition := parseTwitterIndexPosition(sinceOpaqueCursor)
	currentPosition, err := s.currentIndexPosition(ctx)
	if err != nil {
		return err
	}
	nextCursor := currentPosition.opaqueCursor()
	if sinceOpaqueCursor == nextCursor {
		return nil
	}
	incremental := hasPreviousPosition && currentPosition.onlyAddsTo(previousPosition)
	if !incremental {
		previousPosition = twitterIndexPosition{}
	}

	rolesByTweet, err := s.rolesByTweet(ctx)
	if err != nil {
		return err
	}
	dmConvRefs, err := s.loadTwitterDMConversationShortRefs(ctx)
	if err != nil {
		return err
	}

	upserts := make([]*indexcontract.IndexedArchiveRecordUpsert, 0, twitterIndexBatchSize)
	shortRefOnly := dmConvRefs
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
			upserts = make([]*indexcontract.IndexedArchiveRecordUpsert, 0, twitterIndexBatchSize)
		}
		shortRefOnly = nil
		return nil
	}

	if err := s.streamTwitterTweets(ctx, previousPosition, rolesByTweet, &upserts, func() error {
		if len(upserts)+len(shortRefOnly) >= twitterIndexBatchSize {
			return flush(false)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.streamTwitterDMs(ctx, previousPosition.maximumDirectMessageRow, nameDirectMessage, &upserts, &shortRefOnly, func() error {
		if len(upserts)+len(shortRefOnly) >= twitterIndexBatchSize {
			return flush(false)
		}
		return nil
	}); err != nil {
		return err
	}
	return flush(true)
}

func (s *Store) streamTwitterTweets(
	ctx context.Context,
	since twitterIndexPosition,
	rolesByTweet map[string][]string,
	upserts *[]*indexcontract.IndexedArchiveRecordUpsert,
	maybeFlush func() error,
) error {
	const changedTweets = `(rowid > ? or metrics_fetched_at >= ? or id in (select tweet_id from tweet_roles where first_seen_at >= ?))`
	changedTweetsArguments := []any{since.maximumTweetRow, since.latestCountTime, since.latestRoleTime}
	archivedQuotedTweets, err := s.archivedQuotedTweets(ctx, `where t.id in (select quoted_tweet_id from tweets where `+changedTweets+` and coalesce(quoted_tweet_id, '') <> '')`, changedTweetsArguments...)
	if err != nil {
		return fmt.Errorf("read quoted tweets for unified index: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `
		select id, created_at, coalesce(author_handle, ''), coalesce(author_name, ''), text, coalesce(conversation_id, ''),
		       coalesce(quoted_tweet_id, ''), coalesce(raw_json, '')
		from tweets
		where `+changedTweets+` and trim(id) <> ''
		order by rowid
	`, changedTweetsArguments...)
	if err != nil {
		return fmt.Errorf("read tweets for unified index: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id, createdAt, handle, authorName, text, convID, quotedID, rawJSON string
		if err := rows.Scan(&id, &createdAt, &handle, &authorName, &text, &convID, &quotedID, &rawJSON); err != nil {
			return fmt.Errorf("scan tweet for unified index: %w", err)
		}
		role := mostTellingTweetRole(rolesByTweet[id])
		canonical := trawlkit.NewCanonicalArchiveRecordReference(TweetRef(id))
		convKey := "twitter:conv/" + strings.TrimSpace(convID)
		if strings.TrimSpace(convID) == "" {
			convKey = TweetRef(id)
		}
		occUnix, hasTime := parseTwitterTime(createdAt)
		authorDisplayName := ""
		var participants []*indexcontract.ArchiveRecordParticipant
		if strings.TrimSpace(authorName) != "" || strings.TrimSpace(handle) != "" {
			authorDisplayName = DisplayName(authorName, handle)
			participants = []*indexcontract.ArchiveRecordParticipant{{
				DisplayName:     authorDisplayName,
				ParticipantRole: "author",
			}}
		}
		bodyText := strings.TrimSpace(text)
		if strings.Contains(text, "https://t.co/") || quotedID != "" {
			linkedContent := ReadTweetLinkedContent(rawJSON)
			bodyText = strings.TrimSpace(linkedContent.ExpandShortenedURLs(text))
			quoted, archived := archivedQuotedTweets[quotedID]
			if !archived && linkedContent.QuotedTweetFromPayload != nil && linkedContent.QuotedTweetFromPayload.ID == quotedID {
				quoted, archived = *linkedContent.QuotedTweetFromPayload, true
			}
			if archived {
				bodyText = strings.TrimSpace(bodyText + "\n" + QuotedTweetLine(quoted))
			}
		}
		*upserts = append(*upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_SOCIAL_POST,
			ObservedSourceRole:             mapTwitterRole(role),
			ConversationOrThreadIdentifier: convKey,
			DisplayContextTitle:            authorDisplayName,
			MetadataText:                   role,
			OccurredUnixSeconds:            occUnix,
			HasOccurredTime:                hasTime,
			HasTimeOfDay:                   true,
			BodyText:                       bodyText,
			Participants:                   participants,
			StatusLabels:                   searchRowLabels(rolesByTweet[id], text),
		})
		if err := maybeFlush(); err != nil {
			return err
		}
	}
	return rows.Err()
}

// searchRowLabels tell a post someone wrote to the owner, or that the owner
// saved, from one the owner wrote. The row already names the author.
func searchRowLabels(roles []string, tweetText string) []string {
	labels := ArchivedTweetRoleLabels(roles, tweetText)
	if len(labels) > 0 && labels[0] == "Authored" {
		return nil
	}
	if len(labels) == 0 {
		return nil
	}
	return []string{strings.Join(labels, ", ")}
}

// QuotedTweetLine is how a quoted post reads under the quoting post.
func QuotedTweetLine(quoted LinkedTweet) string {
	author := DisplayName(quoted.AuthorName, quoted.AuthorHandle)
	if strings.TrimSpace(quoted.AuthorName) == "" && strings.TrimSpace(quoted.AuthorHandle) == "" {
		author = "a post"
	}
	return "Quoting " + author + ": " + strings.TrimSpace(quoted.TextWithExpandedLinks) + " " + quoted.PublicURL()
}

func (s *Store) streamTwitterDMs(
	ctx context.Context,
	startRow int64,
	nameDirectMessage func(DirectMessage) IndexedDirectMessageNames,
	upserts *[]*indexcontract.IndexedArchiveRecordUpsert,
	shortRefOnly *[]*indexcontract.ShortReferenceOnlyRegistrationEntry,
	maybeFlush func() error,
) error {
	rows, err := s.db.QueryContext(ctx, `select `+dmSelectColumns()+dmFromClause()+`
		where m.rowid > ? and trim(m.id) <> ''
		order by m.rowid
	`, startRow)
	if err != nil {
		return fmt.Errorf("read twitter dms for unified index: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		directMessage, err := scanDirectMessage(rows)
		if err != nil {
			return fmt.Errorf("scan twitter dm for unified index: %w", err)
		}
		canonical := trawlkit.NewCanonicalArchiveRecordReference(DMMessageRef(directMessage.ID))
		text := strings.TrimSpace(directMessage.Text)
		if text == "" {
			*shortRefOnly = append(*shortRefOnly, &indexcontract.ShortReferenceOnlyRegistrationEntry{
				StableRecordReference:   canonical,
				ResolvedRecordReference: canonical,
			})
			continue
		}
		names := nameDirectMessage(directMessage)
		var participants []*indexcontract.ArchiveRecordParticipant
		if names.SenderDisplayName != "" {
			participants = []*indexcontract.ArchiveRecordParticipant{{
				DisplayName:     names.SenderDisplayName,
				ParticipantRole: "sender",
			}}
		}
		role := indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_DIRECT_MESSAGE
		*upserts = append(*upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          canonical,
			ResolvedRecordReference:        canonical,
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_CHAT_MESSAGE,
			ObservedSourceRole:             role,
			ConversationOrThreadIdentifier: DMConversationRef(directMessage.ConversationID),
			DisplayContextTitle:            names.ConversationDisplayName,
			OccurredUnixSeconds:            directMessage.CreatedAt.Unix(),
			HasOccurredTime:                !directMessage.CreatedAt.IsZero(),
			HasTimeOfDay:                   true,
			BodyText:                       text,
			Participants:                   participants,
		})
		if err := maybeFlush(); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) loadTwitterDMConversationShortRefs(ctx context.Context) ([]*indexcontract.ShortReferenceOnlyRegistrationEntry, error) {
	rows, err := s.db.QueryContext(ctx, `select id from dm_conversations order by id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*indexcontract.ShortReferenceOnlyRegistrationEntry
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if strings.TrimSpace(id) == "" {
			continue
		}
		ref := trawlkit.NewCanonicalArchiveRecordReference(DMConversationRef(id))
		out = append(out, &indexcontract.ShortReferenceOnlyRegistrationEntry{
			StableRecordReference:   ref,
			ResolvedRecordReference: ref,
		})
	}
	return out, rows.Err()
}

func mapTwitterRole(role string) indexcontract.ObservedArchiveRecordRole {
	switch role {
	case "authored":
		return indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_AUTHORED
	case "bookmark":
		return indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_BOOKMARK
	case "mention":
		return indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_MENTION
	case "like":
		return indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_LIKE
	case "reply_context":
		return indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_REPLY_CONTEXT
	default:
		return indexcontract.ObservedArchiveRecordRole_OBSERVED_ARCHIVE_RECORD_ROLE_OTHER
	}
}

func parseTwitterTime(raw string) (int64, bool) {
	if unixSeconds, ok := archivetime.ParseRFC3339UnixSeconds(raw); ok {
		return unixSeconds, true
	}
	trimmed := strings.TrimSpace(raw)
	if t, err := time.Parse("2006-01-02 15:04:05", trimmed); err == nil {
		return t.Unix(), true
	}
	return 0, false
}

// twitterIndexPosition is how much of the archive index.db already holds. A
// tweet changes in place when it gains a role or when X is read for it again.
type twitterIndexPosition struct {
	maximumTweetRow         int64
	tweetCount              int64
	maximumDirectMessageRow int64
	directMessageCount      int64
	latestCountTime         string
	latestRoleTime          string
	replacementFingerprint  string
}

const twitterIndexCursorPrefix = "twitter"

func (s *Store) currentIndexPosition(ctx context.Context) (twitterIndexPosition, error) {
	var position twitterIndexPosition
	if err := s.db.QueryRowContext(ctx, `select
(select coalesce(max(rowid), 0) from tweets), (select count(*) from tweets),
(select coalesce(max(rowid), 0) from dm_messages), (select count(*) from dm_messages),
(select coalesce(max(metrics_fetched_at), '') from tweets), (select coalesce(max(first_seen_at), '') from tweet_roles)`).Scan(
		&position.maximumTweetRow, &position.tweetCount,
		&position.maximumDirectMessageRow, &position.directMessageCount,
		&position.latestCountTime, &position.latestRoleTime,
	); err != nil {
		return twitterIndexPosition{}, fmt.Errorf("read twitter index position: %w", err)
	}
	// Changes that reach records already in the index: the names shown on
	// direct messages, and an archive import.
	fingerprint, err := ckstore.FingerprintQueryRows(ctx, s.db,
		`select author_id, handle, display_name from profiles
where author_id in (select participant_author_id from dm_conversations union select sender_author_id from dm_messages)
order by author_id`,
		`select id, title, participant_author_id, inbox_kind from dm_conversations order by id`,
		`select updated_at from update_state where entity_id = 'archive_import' order by entity_type`,
	)
	if err != nil {
		return twitterIndexPosition{}, fmt.Errorf("read twitter names for index position: %w", err)
	}
	position.replacementFingerprint = fingerprint
	return position, nil
}

func (p twitterIndexPosition) onlyAddsTo(previous twitterIndexPosition) bool {
	return p.replacementFingerprint == previous.replacementFingerprint &&
		p.maximumTweetRow >= previous.maximumTweetRow && p.tweetCount >= previous.tweetCount &&
		p.maximumDirectMessageRow >= previous.maximumDirectMessageRow && p.directMessageCount >= previous.directMessageCount
}

func (p twitterIndexPosition) opaqueCursor() string {
	return strings.Join([]string{
		twitterIndexCursorPrefix,
		strconv.FormatInt(p.maximumTweetRow, 10), strconv.FormatInt(p.tweetCount, 10),
		strconv.FormatInt(p.maximumDirectMessageRow, 10), strconv.FormatInt(p.directMessageCount, 10),
		p.latestCountTime, p.latestRoleTime, p.replacementFingerprint,
	}, "|")
}

func parseTwitterIndexPosition(opaqueCursor string) (twitterIndexPosition, bool) {
	parts := strings.Split(opaqueCursor, "|")
	if len(parts) != 8 || parts[0] != twitterIndexCursorPrefix {
		return twitterIndexPosition{}, false
	}
	var counts [4]int64
	for index := range counts {
		count, err := strconv.ParseInt(parts[index+1], 10, 64)
		if err != nil {
			return twitterIndexPosition{}, false
		}
		counts[index] = count
	}
	return twitterIndexPosition{
		maximumTweetRow: counts[0], tweetCount: counts[1],
		maximumDirectMessageRow: counts[2], directMessageCount: counts[3],
		latestCountTime: parts[5], latestRoleTime: parts[6], replacementFingerprint: parts[7],
	}, true
}
