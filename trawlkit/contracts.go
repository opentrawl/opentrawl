package trawlkit

import (
	"context"

	conversation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/conversation"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	message "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/message"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

type Trawler interface {
	RegisteredTrawlerDeclaration() RegisteredTrawlerDeclaration
	LoadTrawlerConfiguration(TrawlerConfigurationFilePath) error
	// Status reports archive counts, the exact last successful update time and
	// whether current human commands work.
	Status(ctx context.Context, req *TrawlerCommandExecutionRequest) (*status.TrawlerStatusResponse, error)
	TrawlerCommands() []TrawlerCommand
}

type Updater interface {
	Update(ctx context.Context, req *TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error)
}

type Searcher interface {
	Search(ctx context.Context, req *TrawlerCommandExecutionRequest, query Query) (*search.TrawlerSearchResponse, error)
}

type WhoMatcher interface {
	Who(ctx context.Context, req *TrawlerCommandExecutionRequest, person string) (*person.TrawlerPersonMatchResponse, error)
}

type PersonMessageCounter interface {
	CountPersonMessages(ctx context.Context, req *TrawlerCommandExecutionRequest, personFilter *person.ExactPersonMessageCountRequest) (*person.ExactPersonMessageCountResponse, error)
}

type ConversationLister interface {
	Conversations(ctx context.Context, req *TrawlerCommandExecutionRequest, q ConversationQuery) (*conversation.ConversationListResponse, error)
}

// ConversationRecordReferenceRecognizer lets `trawl open` skip listing every
// conversation when a link names a message or another record kind.
type ConversationRecordReferenceRecognizer interface {
	CanonicalRecordReferenceNamesConversation(*CanonicalArchiveRecordReference) bool
}

type TrawlerMessageLister interface {
	ListMessages(
		ctx context.Context,
		req *TrawlerCommandExecutionRequest,
		query TrawlerMessageListQuery,
	) (*message.MessageListResponse, error)
}

// RecordOpener receives what the person typed instead of a canonical record
// reference. Photos needs it, because `trawl open` also accepts an Apple photo
// UUID. An external plugin implements CanonicalRecordOpener.
type RecordOpener interface {
	OpenRecord(
		ctx context.Context,
		req *TrawlerCommandExecutionRequest,
		localShortReference *LocalTrawlerShortReference,
	) (*open.OpenRecord, error)
}

// CanonicalRecordOpener opens an archive record identified by its canonical
// record reference after core resolves any human short-reference link.
type CanonicalRecordOpener interface {
	OpenCanonicalRecord(
		ctx context.Context,
		req *TrawlerCommandExecutionRequest,
		canonicalRecordReference *CanonicalArchiveRecordReference,
	) (*open.OpenRecord, error)
}

// ArchiveIndexChangeExporter streams committed archive record changes, short
// references, tombstones, and mechanical join windows so core maintains
// index.db (short references, unified search, and cross-plugin joins) without
// opening the trawler's private database.
type ArchiveIndexChangeExporter interface {
	ExportArchiveIndexChanges(
		ctx context.Context,
		req *TrawlerCommandExecutionRequest,
		sinceOpaqueCursor string,
		emit func(*indexcontract.ArchiveIndexChangeBatch) error,
	) error
}

type TrawlerSpecificOpenedRecordPresentationActionBuilder interface {
	BuildTrawlerSpecificOpenedRecordPresentationActions(
		openedRecord *open.OpenRecord,
	) (render.TrawlerSpecificCommandActions, error)
}

type PeopleSnapshotProvider interface {
	PeopleSnapshot(ctx context.Context, req *TrawlerCommandExecutionRequest) (*person.TrawlerPeopleSnapshot, error)
}

// PeopleReconciler owns the durable People archive and can replace one
// source's identities with that source's current typed snapshot.
type PeopleReconciler interface {
	ReconcilePeopleSnapshot(
		ctx context.Context,
		req *TrawlerCommandExecutionRequest,
		peopleSnapshotTrawler *RegisteredTrawlerIdentity,
		snapshot *person.TrawlerPeopleSnapshot,
	) (*update.TrawlerArchiveUpdateReport, error)
}

type SuccessfullyCompletedArchiveUpdateRecorder interface {
	RecordSuccessfullyCompletedArchiveUpdate(
		ctx context.Context,
		req *TrawlerCommandExecutionRequest,
	) error
}
