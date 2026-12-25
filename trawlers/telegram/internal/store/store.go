package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"

	// C SQLite via cgo, matching trawlkit/store after the modernc→mattn swap:
	// the pure-Go driver ran hot paths 10-100x slower. Requires
	// -tags sqlite_fts5; the monorepo devenv sets it via GOFLAGS.
	_ "github.com/mattn/go-sqlite3"
)

type Store struct {
	db   *sql.DB
	path string
}

type ImportStats struct {
	SourcePath             string
	Chats                  int
	Messages               int
	MediaMessages          int
	MediaFiles             int
	MediaBytes             int64
	RemoteMediaCandidates  int
	RemoteMediaAttempted   int
	RemoteMediaDownloads   int
	RemoteMediaMissing     int
	RemoteMediaUnavailable int
	RemoteMediaTimeouts    int
	RemoteMediaErrors      int
	StartedAt              time.Time
	FinishedAt             time.Time
}

// MessageMediaUpdate attaches an archived file without rewriting the message
// projection that discovered it.
type MessageMediaUpdate struct {
	SourcePK  int64
	MediaPath string
	MediaSize int64
}

// UpdateMessageMedia fills missing attachment paths atomically. A concurrent
// update that already attached a file wins; this operation never replaces it.
func (s *Store) UpdateMessageMedia(ctx context.Context, updates []MessageMediaUpdate) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	updated := 0
	for _, update := range updates {
		path := strings.TrimSpace(update.MediaPath)
		if update.SourcePK == 0 || path == "" {
			continue
		}
		result, err := tx.ExecContext(ctx, `update messages set media_path=?, media_size=? where source_pk=? and media_type<>'' and coalesce(media_path,'')=''`, path, update.MediaSize, update.SourcePK)
		if err != nil {
			return 0, err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		updated += int(count)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

type Status struct {
	ArchiveMessageCountAfterLastSuccessfullyCompletedUpdate      int
	ArchiveConversationCountAfterLastSuccessfullyCompletedUpdate int
	ArchiveSourcePathUsedByLastSuccessfullyCompletedUpdate       string
	LastSuccessfullyCompletedArchiveUpdateTime                   time.Time
	NewestArchivedMessageTime                                    time.Time
	HasSuccessfullyCompletedArchiveUpdate                        bool
}

type Chat struct {
	JID                                                                        string
	AccountScopedConversationIdentifierForConversationAcrossTelegramMigrations string
	Kind                                                                       string
	Name                                                                       string
	Username                                                                   string
	LastMessageAt                                                              time.Time
	UnreadCount                                                                int
}

type Contact struct {
	JID       string
	PeerType  string
	Phone     string
	FullName  string
	FirstName string
	LastName  string
	Username  string
}

type ParticipantMatch struct {
	JID         string
	DisplayName string
}

type WhoCandidate struct {
	Who          string
	Identifiers  []string
	LastSeen     time.Time
	Messages     int
	Participants []ParticipantMatch

	aliases   []string
	matchRank int
}

type GroupParticipant struct {
	GroupJID    string
	UserJID     string
	ContactName string
	FirstName   string
}

type Message struct {
	SourcePK      int64
	ChatJID       string
	ChatName      string
	ChatKind      string
	MessageID     string
	SenderJID     string
	SenderName    string
	Timestamp     time.Time
	EditTime      time.Time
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
	Snippet       string
	SearchMatches []MessageSearchMatch
}

type MessageSearchMatch struct {
	Field string
	Runs  []ckstore.FTS5TextRun
}

type MessageFilter struct {
	Query        string
	ChatJID      string
	Sender       string
	PersonFilter *trawlkit.ResolvedPersonFilter
	Limit        int
	After        *time.Time
	Before       *time.Time
	FromMe       *bool
	HasMedia     bool
	Pinned       bool
	Asc          bool

	ResolvedPersonFilterParticipants      []ParticipantMatch
	PersonFilterWasResolvedToParticipants bool
}

func (filter MessageFilter) AllowsFilterOnlySearch() bool {
	return filter.PersonFilter != nil || filter.After != nil || filter.Before != nil
}

func Use(st *ckstore.Store) *Store {
	return &Store{db: st.DB(), path: st.Path()}
}

// ApplySchema creates the tables and indexes that an archive lacks.
func (s *Store) ApplySchema(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, schemaSQL+indexSQL)
	return err
}

func (s *Store) Path() string { return s.path }

func (s *Store) RecordSuccessfullyCompletedArchiveUpdate(ctx context.Context, archiveSourcePath string, successfullyCompletedAt time.Time) error {
	archiveSourcePath = strings.TrimSpace(archiveSourcePath)
	if archiveSourcePath == "" {
		return errors.New("telegram archive source path is required")
	}
	if successfullyCompletedAt.IsZero() {
		return errors.New("telegram archive update completion time is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	_, err = tx.ExecContext(ctx, `
insert into last_successfully_completed_archive_update (
	last_successfully_completed_archive_update_id,
	archive_message_count,
	archive_conversation_count,
	archive_folder_count,
	archive_source_path,
	successfully_completed_at_unix_milliseconds
)
select 1,
	(select count(*) from messages),
	(select count(distinct account_scoped_conversation_identifier_for_conversation_across_telegram_migrations) from chats),
	0, -- installed archives have a count of folders that may not be null
	?, ?
on conflict(last_successfully_completed_archive_update_id) do update set
	archive_message_count = excluded.archive_message_count,
	archive_conversation_count = excluded.archive_conversation_count,
	archive_source_path = excluded.archive_source_path,
	successfully_completed_at_unix_milliseconds = excluded.successfully_completed_at_unix_milliseconds`,
		archiveSourcePath,
		successfullyCompletedAt.UTC().UnixMilli(),
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// MergeObserved updates records returned by a partial acquisition without
// treating records absent from that acquisition as deleted from the source.
func (s *Store) MergeObserved(
	ctx context.Context,
	contacts []Contact,
	chats []Chat,
	participants []GroupParticipant,
	messages []Message,
) (UpdateStats, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return UpdateStats{}, err
	}
	defer rollback(tx)
	updateStats, changedMessages, err := observedMessageChanges(ctx, tx, messages)
	if err != nil {
		return UpdateStats{}, err
	}
	if err := insertContacts(ctx, tx, contacts); err != nil {
		return UpdateStats{}, err
	}
	for _, c := range chats {
		observedAccountScopedConversationIdentifierForConversationAcrossTelegramMigrations :=
			strings.TrimSpace(c.AccountScopedConversationIdentifierForConversationAcrossTelegramMigrations)
		accountScopedConversationIdentifierForConversationAcrossTelegramMigrations :=
			accountScopedConversationIdentifierAcrossTelegramMigrations(c)
		if _, err := tx.ExecContext(ctx, `insert into chats(id,account_scoped_conversation_identifier_for_conversation_across_telegram_migrations,kind,name,username,last_message_at,unread_count) values(?,?,?,?,?,?,?) on conflict(id) do update set account_scoped_conversation_identifier_for_conversation_across_telegram_migrations=case when ? <> '' then ? else chats.account_scoped_conversation_identifier_for_conversation_across_telegram_migrations end, kind=excluded.kind, name=excluded.name, username=excluded.username, last_message_at=excluded.last_message_at, unread_count=excluded.unread_count`,
			parseInt64(c.JID),
			accountScopedConversationIdentifierForConversationAcrossTelegramMigrations,
			c.Kind,
			c.Name,
			c.Username,
			unix(c.LastMessageAt),
			c.UnreadCount,
			observedAccountScopedConversationIdentifierForConversationAcrossTelegramMigrations,
			observedAccountScopedConversationIdentifierForConversationAcrossTelegramMigrations,
		); err != nil {
			return UpdateStats{}, err
		}
	}
	if err := insertGroupParticipants(ctx, tx, participants); err != nil {
		return UpdateStats{}, err
	}
	if err := upsertMessages(ctx, tx, changedMessages); err != nil {
		return UpdateStats{}, err
	}
	return updateStats, tx.Commit()
}

func accountScopedConversationIdentifierAcrossTelegramMigrations(chat Chat) string {
	accountScopedConversationIdentifierForConversationAcrossTelegramMigrations :=
		strings.TrimSpace(chat.AccountScopedConversationIdentifierForConversationAcrossTelegramMigrations)
	if accountScopedConversationIdentifierForConversationAcrossTelegramMigrations != "" {
		return accountScopedConversationIdentifierForConversationAcrossTelegramMigrations
	}
	return strings.TrimSpace(chat.JID)
}

func insertContacts(ctx context.Context, tx *sql.Tx, contacts []Contact) error {
	for _, c := range contacts {
		if strings.TrimSpace(c.JID) == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `insert into contacts(jid,peer_type,phone,full_name,first_name,last_name,username) values(?,?,?,?,?,?,?) on conflict(jid) do update set peer_type=excluded.peer_type, phone=excluded.phone, full_name=excluded.full_name, first_name=excluded.first_name, last_name=excluded.last_name, username=excluded.username`,
			c.JID, c.PeerType, c.Phone, c.FullName, c.FirstName, c.LastName, c.Username); err != nil {
			return err
		}
	}
	return nil
}

func insertGroupParticipants(ctx context.Context, tx *sql.Tx, participants []GroupParticipant) error {
	for _, p := range mergeGroupParticipants(participants) {
		if _, err := tx.ExecContext(ctx, `insert into group_participants(group_jid,user_jid,contact_name,first_name) values(?,?,?,?) on conflict(group_jid,user_jid) do update set contact_name=excluded.contact_name, first_name=excluded.first_name`,
			p.GroupJID, p.UserJID, p.ContactName, p.FirstName); err != nil {
			return err
		}
	}
	return nil
}

func mergeGroupParticipants(participants []GroupParticipant) []GroupParticipant {
	byKey := map[string]GroupParticipant{}
	for _, p := range participants {
		p.GroupJID = strings.TrimSpace(p.GroupJID)
		p.UserJID = strings.TrimSpace(p.UserJID)
		p.ContactName = strings.Join(strings.Fields(p.ContactName), " ")
		p.FirstName = strings.Join(strings.Fields(p.FirstName), " ")
		if p.GroupJID == "" || p.UserJID == "" {
			continue
		}
		key := p.GroupJID + "\x00" + p.UserJID
		existing := byKey[key]
		if existing.ContactName == "" {
			existing.ContactName = p.ContactName
		}
		if existing.FirstName == "" {
			existing.FirstName = p.FirstName
		}
		existing.GroupJID = p.GroupJID
		existing.UserJID = p.UserJID
		byKey[key] = existing
	}
	out := make([]GroupParticipant, 0, len(byKey))
	for _, p := range byKey {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GroupJID != out[j].GroupJID {
			return out[i].GroupJID < out[j].GroupJID
		}
		return out[i].UserJID < out[j].UserJID
	})
	return out
}

// upsertMessages gives a changed message a new rowid, above all others, so that
// the index export finds it as it finds a new one.
func upsertMessages(ctx context.Context, tx *sql.Tx, messages []Message) error {
	for _, m := range messages {
		if _, err := tx.ExecContext(ctx, `delete from messages_fts where rowid = (select rowid from messages where source_pk = ?)`, m.SourcePK); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `insert into messages(source_pk,chat_jid,chat_name,msg_id,sender_jid,sender_name,ts,from_me,text,message_type,media_type,media_title,media_path,media_size,metadata_type,metadata_title,metadata_url,metadata_json,topic_id,reply_to_msg_id,reply_to_chat_jid,thread_id,edit_ts,forward_json,reactions_json,views,forwards,replies_count,pinned) values(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) on conflict(source_pk) do update set rowid=(select max(rowid)+1 from messages), chat_jid=excluded.chat_jid, chat_name=excluded.chat_name, msg_id=excluded.msg_id, sender_jid=excluded.sender_jid, sender_name=excluded.sender_name, ts=excluded.ts, from_me=excluded.from_me, text=excluded.text, message_type=excluded.message_type, media_type=excluded.media_type, media_title=excluded.media_title, media_path=excluded.media_path, media_size=excluded.media_size, metadata_type=excluded.metadata_type, metadata_title=excluded.metadata_title, metadata_url=excluded.metadata_url, metadata_json=excluded.metadata_json, topic_id=excluded.topic_id, reply_to_msg_id=excluded.reply_to_msg_id, reply_to_chat_jid=excluded.reply_to_chat_jid, thread_id=excluded.thread_id, edit_ts=excluded.edit_ts, forward_json=excluded.forward_json, reactions_json=excluded.reactions_json, views=excluded.views, forwards=excluded.forwards, replies_count=excluded.replies_count, pinned=excluded.pinned`,
			m.SourcePK, m.ChatJID, m.ChatName, m.MessageID, m.SenderJID, m.SenderName, unix(m.Timestamp), boolInt(m.FromMe), m.Text, m.MessageType, m.MediaType, m.MediaTitle, m.MediaPath, m.MediaSize, m.MetadataType, m.MetadataTitle, m.MetadataURL, m.MetadataJSON, m.TopicID, m.ReplyToID, m.ReplyToChat, m.ThreadID, unix(m.EditTime), m.ForwardJSON, m.ReactionsJSON, m.Views, m.Forwards, m.RepliesCount, boolInt(m.Pinned)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `insert into messages_fts(rowid,text,chat,sender,media) values((select rowid from messages where source_pk=?),?,?,?,?)`,
			m.SourcePK, m.Text, m.ChatName, m.SenderName, strings.TrimSpace(m.MediaTitle+" "+m.MetadataTitle)); err != nil {
			return err
		}
	}
	return nil
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().Unix()
}

func fromUnix(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}
func rollback(tx *sql.Tx) { _ = tx.Rollback() }

func parseInt64(s string) int64 {
	var out int64
	_, _ = fmt.Sscan(s, &out)
	return out
}
