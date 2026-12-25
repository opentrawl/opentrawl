package archive

import (
	"time"

	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	"github.com/opentrawl/opentrawl/trawlkit/store"
	"github.com/opentrawl/opentrawl/trawlkit/whomatch"
)

type UpdateResult struct {
	Chats           int
	Participants    int
	Messages        int
	ExtractElapsed  time.Duration
	ContactsElapsed time.Duration
	MapElapsed      time.Duration
	WriteElapsed    time.Duration
	TotalElapsed    time.Duration
}

type Status struct {
	LastUpdateAt                                               time.Time
	Chats                                                      int64
	Messages                                                   int64
	ArchiveContainsMessageAvailableThroughConversationCommands bool
	LatestMessageDate                                          int64
}

type ChatSummary struct {
	ChatID                            string
	Title                             string
	Kind                              string
	ParticipantCount                  int64
	ConversationParticipantIdentities []ConversationParticipantIdentity
	LatestMessageDate                 int64
	// Unread is the count of received messages the owner has not read. It is
	// nil when read by Chat, which does not count it.
	Unread *int64
}

type ConversationParticipantIdentity struct {
	ExactPersonFilterIdentifier *person.ExactPersonFilterIdentifier
	PersonDisplayName           string
}

type MessageRow struct {
	MessageID      string
	ChatID         string
	SenderLabel    string
	Time           time.Time
	FromMe         bool
	Text           string
	HasAttachments bool
}

type MessageContext struct {
	Chat                ChatSummary
	Message             MessageRow
	MessagesNewestFirst []MessageRow
	BeforeTruncated     bool
	AfterTruncated      bool
}

type SearchOptions struct {
	Limit     int
	Who       *WhoCandidate
	After     int64
	HasAfter  bool
	Before    int64
	HasBefore bool
}

type SearchPage struct {
	Items []SearchResult
	Total int64
}

type SearchResult struct {
	MessageID                             string
	ChatID                                string
	ChatTitle                             string
	ChatKind                              string
	ChatParticipantCount                  int64
	ChatConversationParticipantIdentities []ConversationParticipantIdentity
	SenderLabel                           string
	Time                                  time.Time
	FromMe                                bool
	HasAttachments                        bool
	Text                                  string
	Snippet                               string
	MatchingTextRuns                      []store.FTS5TextRun
}

type ContactMapping struct {
	Kind             string
	NormalizedHandle string
	ContactKey       string
	DisplayName      string
}

type OwnerHandle struct {
	Kind             string
	NormalizedHandle string
}

type WhoCandidate struct {
	Who         string
	Identifiers []string
	LastSeen    time.Time
	Messages    int64

	includeFromMe                bool
	handleRowIDs                 []int64
	matchRank                    whomatch.Rank
	trawlerOwnedPersonIdentifier string
}
