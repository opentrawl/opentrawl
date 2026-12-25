package beeper

import (
	"context"
	"fmt"
	"strings"

	"github.com/opentrawl/opentrawl/plugins/trawl-beeper/internal/beeperstore"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/openrecord"
	message "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/message"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

const beeperOpenMessageWindowEachSide = 12

// CanonicalRecordReferenceNamesConversation lets OpenTrawl open a message
// without listing every conversation first.
func (*BeeperTrawler) CanonicalRecordReferenceNamesConversation(canonicalRecordReference *trawlkit.CanonicalArchiveRecordReference) bool {
	return strings.HasPrefix(trawlkit.CanonicalArchiveRecordReferenceText(canonicalRecordReference), beeperstore.BeeperChatRefPrefix)
}

// OpenCanonicalRecord opens a message with the messages around it. OpenTrawl
// opens a conversation itself, from the list that Conversations returns.
func (t *BeeperTrawler) OpenCanonicalRecord(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	canonicalRecordReference *trawlkit.CanonicalArchiveRecordReference,
) (*open.OpenRecord, error) {
	st, err := beeperstore.UseExisting(req.OpenedTrawlerArchiveStore, req.TrawlerArchivePaths.TrawlerArchivePath)
	if err != nil {
		return nil, archiveFailure(fmt.Errorf("open beeper archive: %w", err))
	}

	refText := strings.TrimSpace(trawlkit.CanonicalArchiveRecordReferenceText(canonicalRecordReference))
	if !strings.HasPrefix(refText, beeperTrawlerIdentifier+":") {
		return nil, commandFailure(1, "foreign_ref", render.LinkIsForAnotherTrawler())
	}

	if messageID, ok := beeperstore.ParseBeeperCanonicalMessageID(refText); ok {
		return t.openBeeperMessage(ctx, st, messageID)
	}
	if t.CanonicalRecordReferenceNamesConversation(canonicalRecordReference) {
		return nil, commandFailure(1, "not_found", render.NoArchiveRecordHasLink(render.ArchiveRecordKindNounConversation))
	}
	return nil, commandFailure(1, "invalid_ref", render.LinkIsNotValid())
}

func (t *BeeperTrawler) openBeeperMessage(
	ctx context.Context,
	st *beeperstore.BeeperArchiveStore,
	messageID string,
) (*open.OpenRecord, error) {
	target, err := st.MessageByID(ctx, messageID)
	if err != nil {
		if beeperstore.ErrorsIsNoRows(err) {
			return nil, commandFailure(1, "not_found", render.NoArchiveRecordHasLink(render.ArchiveRecordKindNounMessage))
		}
		return nil, err
	}
	window, err := st.MessageWindow(ctx, target, beeperOpenMessageWindowEachSide)
	if err != nil {
		return nil, err
	}
	participants, err := st.ConversationParticipantIdentities(ctx, target.ChatID)
	if err != nil {
		return nil, err
	}
	participantNames := make([]string, 0, len(participants))
	for _, p := range participants {
		if name := strings.TrimSpace(p.PersonDisplayName); name != "" {
			participantNames = append(participantNames, name)
		}
	}

	contextRecords := make([]*message.MessageRecord, 0, 2*beeperOpenMessageWindowEachSide+1)
	for _, msg := range window.MessagesNewestFirst() {
		contextRecords = append(contextRecords, projectBeeperMessageRecord(msg))
	}

	openedRef := trawlkit.NewCanonicalArchiveRecordReference(beeperstore.BeeperMessageRef(target.MessageID))
	opened := &message.OpenedMessageRecordWithConversationContext{
		ConversationDisplayName:                      beeperstore.FormatNetworkChatDisplayTitle(target.Network, target.ChatTitle),
		ConversationParticipantDisplayNames:          participantNames,
		ConversationContextMessageRecordsNewestFirst: contextRecords,
		OpenedMessageRecordReference:                 openedRef,
		OpenedMessageRecordAnchor:                    trawlkit.NewRecordAnchorIdentifier(trawlkit.MatchAnchorID),
		EarlierConversationContextMessagesOmitted:    window.BeforeTruncated,
		LaterConversationContextMessagesOmitted:      window.AfterTruncated,
		ConversationRecordReference:                  trawlkit.NewCanonicalArchiveRecordReference(beeperstore.BeeperChatRef(target.ChatID)),
	}
	record := &open.OpenRecord{
		RecordTrawler:            t.RegisteredTrawlerDeclaration().RegisteredTrawler,
		CanonicalRecordReference: openedRef,
		TypedOpenedRecord: &open.OpenRecord_OpenedMessageRecordWithConversationContext{
			OpenedMessageRecordWithConversationContext: opened,
		},
	}
	if err := openrecord.Validate(record); err != nil {
		return nil, err
	}
	return record, nil
}
