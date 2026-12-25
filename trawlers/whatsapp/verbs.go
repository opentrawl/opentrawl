package whatsapp

import (
	"context"
	"errors"
	"flag"
	"strings"

	"github.com/opentrawl/opentrawl/trawlers/whatsapp/internal/store"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/output"
	conversation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/conversation"
	message "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/message"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Conversations implements trawlkit.ConversationLister. WhatsApp Desktop
// stores a real unread count per conversation, so the plain list and the
// --unread filter are answered from the store.
func (c *Crawler) Conversations(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, q trawlkit.ConversationQuery) (*conversation.ConversationListResponse, error) {
	limit := q.Limit
	if q.All {
		limit = 0
	} else if limit > 0 {
		limit++
	}
	st := store.Use(req.OpenedTrawlerArchiveStore)
	rows, err := st.ListChats(ctx, limit, q.Unread)
	if err != nil {
		return nil, err
	}
	moreConversationRecordsExist := !q.All && q.Limit > 0 && len(rows) > q.Limit
	if moreConversationRecordsExist {
		rows = rows[:q.Limit]
	}
	conversationRecords := make([]*conversation.ConversationRecord, 0, len(rows))
	for _, row := range rows {
		unreadMessageCount := uint64(row.UnreadCount)
		conversationRecord := &conversation.ConversationRecord{
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(
				store.ChatRef(row.JID),
			),
			UnreadMessageCount: &unreadMessageCount,
		}
		if !row.LastMessageAt.IsZero() {
			conversationRecord.MostRecentConversationActivityTime = timestamppb.New(row.LastMessageAt)
		}
		participantIdentities, err := st.ConversationParticipantIdentitiesObservedByTrawlerArchive(
			ctx,
			row.JID,
		)
		if err != nil {
			return nil, err
		}
		if len(participantIdentities) > 0 {
			conversationRecord.ConversationParticipantIdentitiesObservedByTrawlerArchive =
				conversationParticipantIdentitiesObservedByTrawlerArchive(participantIdentities)
		}
		if row.Kind != "dm" {
			conversationRecord.ConversationDisplayName = whatsappConversationTitle(row)
		}
		conversationRecords = append(conversationRecords, conversationRecord)
	}
	return &conversation.ConversationListResponse{
		ConversationRecordsNewestFirst: conversationRecords,
		MoreConversationRecordsExist:   moreConversationRecordsExist,
	}, nil
}

func whatsappConversationTitle(conversation store.Chat) string {
	return humanDisplayName(conversation.Name)
}

type messageFlagValues struct {
	sender   string
	fromMe   bool
	fromThem bool
	hasMedia bool
}

func (c *Crawler) bindMessageFlags(fs *flag.FlagSet) {
	c.messageFlags = messageFlagValues{}
	fs.StringVar(&c.messageFlags.sender, "sender", "", "Show only messages from `PERSON`")
	fs.BoolVar(&c.messageFlags.fromMe, "from-me", false, "Show only messages sent by you")
	fs.BoolVar(&c.messageFlags.fromThem, "from-them", false, "Show only messages sent by other people")
	fs.BoolVar(&c.messageFlags.hasMedia, "has-media", false, "Show only messages with media")
}

func (f messageFlagValues) resolve(query trawlkit.TrawlerMessageListQuery) (store.MessageFilter, error) {
	if f.fromMe && f.fromThem {
		return store.MessageFilter{}, render.OptionsCannotBeUsedTogether("from-me", "from-them")
	}
	out := store.MessageFilter{
		Sender:   f.sender,
		Limit:    query.MaximumReturnedMessageCount,
		HasMedia: f.hasMedia,
	}
	if f.fromMe {
		v := true
		out.FromMe = &v
	}
	if f.fromThem {
		v := false
		out.FromMe = &v
	}
	if !query.After.IsZero() {
		after := query.After
		out.After = &after
	}
	if !query.Before.IsZero() {
		before := query.Before
		out.Before = &before
	}
	return out, nil
}

func (c *Crawler) ListMessages(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	query trawlkit.TrawlerMessageListQuery,
) (*message.MessageListResponse, error) {
	filter, err := c.messageFlags.resolve(query)
	if err != nil {
		return nil, output.UsageError{Err: err}
	}
	filter.ChatJID, err = req.ResolveLocalConversationShortReferenceToProviderNativeConversationIdentifier(
		ctx,
		trawlkit.NewLocalTrawlerShortReference(
			query.OptionalLocalConversationShortReferenceForRestrictingMessagesToOneConversation,
		),
		store.ChatRefPrefix,
	)
	if errors.Is(err, trawlkit.ErrLocalConversationShortReferenceDoesNotIdentifyConversation) {
		return nil, output.UsageError{Err: render.LinkIsNotForArchiveRecordKind(render.ArchiveRecordKindNounConversation)}
	}
	if errors.Is(err, trawlkit.ErrUnknownShortRef) {
		return nil, render.NoArchiveRecordHasLink(render.ArchiveRecordKindNounConversation)
	}
	if errors.Is(err, trawlkit.ErrAmbiguousShortRef) {
		return nil, output.UsageError{Err: render.SeveralArchiveRecordsHaveLink(render.ArchiveRecordKindNounConversation)}
	}
	if err != nil {
		return nil, err
	}
	st := store.Use(req.OpenedTrawlerArchiveStore)
	messages, total, err := st.MessagesAndTotalCount(ctx, filter)
	if err != nil {
		return nil, err
	}
	messageRecords := make([]*message.MessageRecord, 0, len(messages))
	memberDisplayNamesByUntitledGroupJID := map[string][]string{}
	for _, message := range messages {
		memberDisplayNames, alreadyRead := memberDisplayNamesByUntitledGroupJID[message.ChatJID]
		if !alreadyRead && message.ChatKind == "group" && whatsappMessageConversationName(message) == "" {
			memberDisplayNames, err = conversationParticipantDisplayNames(ctx, st, message.ChatJID)
			if err != nil {
				return nil, err
			}
			memberDisplayNamesByUntitledGroupJID[message.ChatJID] = memberDisplayNames
		}
		messageRecords = append(messageRecords, projectMessageRecord(message, whatsappConversationDisplayName(message, memberDisplayNames)))
	}
	conversationDisplayNameForRestrictedMessageRecords := ""
	if filter.ChatJID != "" && len(messageRecords) > 0 {
		conversationDisplayNameForRestrictedMessageRecords = messageRecords[0].GetConversationDisplayName()
	}
	return &message.MessageListResponse{
		MessageRecordsNewestFirst: messageRecords,
		TotalMatchingMessageCount: uint64(total),
		MoreMatchingMessagesExist: total > len(messages),
		ConversationDisplayNameForMessageRecordsRestrictedToOneConversation: conversationDisplayNameForRestrictedMessageRecords,
	}, nil
}

func whatsappMessageCommandPeople(message store.Message) []*person.PersonRelatedToArchiveRecord {
	people := []*person.PersonRelatedToArchiveRecord{{
		PersonDisplayName:         "me",
		PersonRoleInArchiveRecord: person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_RECIPIENT,
	}}
	if message.FromMe {
		people[0].PersonRoleInArchiveRecord = person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_SENDER
		if message.ChatKind == "dm" {
			if recipientDisplayName := whatsappCounterpartyDisplayName(message.ChatName, message.ChatJID); recipientDisplayName != "" {
				people = append(people, &person.PersonRelatedToArchiveRecord{
					PersonDisplayName:         recipientDisplayName,
					PersonRoleInArchiveRecord: person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_RECIPIENT,
				})
			}
		}
		return people
	}
	if senderDisplayName := whatsappMessageSenderDisplayName(message); senderDisplayName != "" {
		people = append(people, &person.PersonRelatedToArchiveRecord{
			PersonDisplayName:         senderDisplayName,
			PersonRoleInArchiveRecord: person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_SENDER,
		})
	}
	return people
}

func (*Crawler) CanonicalRecordReferenceNamesConversation(canonicalRecordReference *trawlkit.CanonicalArchiveRecordReference) bool {
	return strings.HasPrefix(trawlkit.CanonicalArchiveRecordReferenceText(canonicalRecordReference), store.ChatRefPrefix)
}
