package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	"github.com/opentrawl/opentrawl/trawlkit/state"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
	"github.com/opentrawl/opentrawl/trawlkit/whomatch"

	// C SQLite via cgo, matching trawlkit/store after the modernc production
	// incidents. Requires -tags sqlite_fts5; the monorepo devenv sets GOFLAGS.
	_ "github.com/mattn/go-sqlite3"
)

const (
	MessageRefPrefix = "whatsapp:msg/"
	// ChatRefPrefix is the provider-native prefix for a canonical conversation record.
	ChatRefPrefix = "whatsapp:chat/"
	ownerWhoKey   = "owner:me"

	updateSource      = "whatsapp"
	updateEntityType  = "update"
	stateLastImportAt = "last_import_at"

	messageSelectColumns = `source_pk, chat_jid, chat_name, msg_id, sender_jid, sender_name, ts, from_me, text, raw_type, message_type, media_type, media_title, media_path, media_url, media_size, coalesce((select kind from chats where jid = messages.chat_jid), '') as chat_kind`
)

type Store struct {
	store *ckstore.Store
	db    *sql.DB
}

func ChatRef(jid string) string {
	jid = strings.TrimSpace(jid)
	if jid == "" {
		return ""
	}
	return ChatRefPrefix + jid
}

type ImportStats struct {
	Chats           int
	Participants    int
	Messages        int
	MediaMessages   int
	TotalElapsed    time.Duration
	SnapshotElapsed time.Duration
	ExtractElapsed  time.Duration
	MediaElapsed    time.Duration
	WriteElapsed    time.Duration
}

type Status struct {
	Chats         int
	Messages      int
	NewestMessage time.Time
	LastImportAt  time.Time
}

// Chat is one conversation. The import merges the sessions WhatsApp keeps for
// it with RawSessionType, which the archive does not store.
type Chat struct {
	JID            string
	Kind           string
	Name           string
	LastMessageAt  time.Time
	UnreadCount    int
	RawSessionType int
}

type ConversationParticipantIdentity struct {
	PersonDisplayName                                    string
	ExactPersonFilterIdentifiersObservedByTrawlerArchive []*person.ExactPersonFilterIdentifier
}

type Contact struct {
	JID          string
	Phone        string
	FullName     string
	FirstName    string
	LastName     string
	BusinessName string
	Username     string
	LID          string
}

type GroupParticipant struct {
	GroupJID    string
	UserJID     string
	ContactName string
	IsActive    bool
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
	FromMe        bool
	Text          string
	RawType       int
	MessageType   string
	MediaType     string
	MediaTitle    string
	MediaPath     string
	MediaURL      string
	MediaSize     int64
	SearchMatches []MessageSearchMatch
}

type MessageSearchMatch struct {
	Field string
	Runs  []ckstore.FTS5TextRun
}

type MessageFilter struct {
	Query                               string
	ChatJID                             string
	Sender                              string
	SenderParticipantKeys               []string
	PersonFilter                        *trawlkit.ResolvedPersonFilter
	ResolvedPersonFilterParticipantKeys []string
	Limit                               int
	After                               *time.Time
	Before                              *time.Time
	FromMe                              *bool
	HasMedia                            bool
}

type WhoResolution struct {
	ParticipantKeys []string
	Candidates      []WhoCandidate
	matchRank       whomatch.Rank
}

type WhoCandidate struct {
	Who             string
	Identifiers     []string
	LastSeen        time.Time
	Messages        int
	ParticipantKeys []string
}

func Use(st *ckstore.Store) *Store {
	return &Store{store: st, db: st.DB()}
}

func (s *Store) Path() string {
	return s.store.Path()
}

// ApplySchema creates the tables and indexes that an archive lacks.
func (s *Store) ApplySchema(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, schemaSQL+state.Schema)
	return err
}
