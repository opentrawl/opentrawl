package telegram

import (
	"context"
	"errors"
	"strings"

	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/store"
	"github.com/opentrawl/opentrawl/trawlkit"
	message "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/message"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (c *Crawler) ListMessages(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	query trawlkit.TrawlerMessageListQuery,
) (*message.MessageListResponse, error) {
	filter, err := c.messageFilter(query)
	if err != nil {
		return nil, err
	}
	filter.ChatJID, err = req.ResolveLocalConversationShortReferenceToProviderNativeConversationIdentifier(
		ctx,
		trawlkit.NewLocalTrawlerShortReference(
			query.OptionalLocalConversationShortReferenceForRestrictingMessagesToOneConversation,
		),
		store.ChatRefPrefix,
	)
	if errors.Is(err, trawlkit.ErrLocalConversationShortReferenceDoesNotIdentifyConversation) {
		return nil, usageErr(render.LinkIsNotForArchiveRecordKind(render.ArchiveRecordKindNounConversation))
	}
	if errors.Is(err, trawlkit.ErrUnknownShortRef) {
		return nil, commandErr(1, "not_found", render.NoArchiveRecordHasLink(render.ArchiveRecordKindNounConversation))
	}
	if errors.Is(err, trawlkit.ErrAmbiguousShortRef) {
		return nil, usageErr(render.SeveralArchiveRecordsHaveLink(render.ArchiveRecordKindNounConversation))
	}
	if err != nil {
		return nil, err
	}
	st := store.Use(req.OpenedTrawlerArchiveStore)
	if name := strings.TrimSpace(c.messages.Who); name != "" {
		if err := restrictMessagesToPersonNamed(ctx, st, name, &filter); err != nil {
			return nil, err
		}
	}
	messages, err := st.Messages(ctx, filter)
	if err != nil {
		return nil, err
	}
	total, err := st.CountMessages(ctx, filter)
	if err != nil {
		return nil, err
	}
	messageRecords := make([]*message.MessageRecord, 0, len(messages))
	for _, telegramMessage := range messages {
		messageRecord := &message.MessageRecord{
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(
				store.MessageRef(telegramMessage.SourcePK),
			),
			PeopleRelatedToMessage:                 telegramMessagePeople(telegramMessage),
			MessageText:                            messageText(telegramMessage),
			ConversationDisplayName:                messageWhere(telegramMessage),
			MessageMedia:                           telegramMessageMedia(telegramMessage),
			MessageDirectionRelativeToArchiveOwner: trawlkit.MessageDirectionFromSentByArchiveOwner(telegramMessage.FromMe),
		}
		if !telegramMessage.Timestamp.IsZero() {
			messageRecord.MessageTime = &presentation.ArchiveRecordAssociatedTimeForDisplay{
				ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_ExactTime{ExactTime: timestamppb.New(telegramMessage.Timestamp)},
			}
		}
		messageRecords = append(messageRecords, messageRecord)
	}
	conversationDisplayNameForRestrictedMessageRecords := ""
	if filter.ChatJID != "" && len(messages) > 0 {
		conversationDisplayNameForRestrictedMessageRecords = messageWhere(messages[0])
	}
	return &message.MessageListResponse{
		MessageRecordsNewestFirst: messageRecords,
		TotalMatchingMessageCount: uint64(total),
		MoreMatchingMessagesExist: total > len(messages),
		ConversationDisplayNameForMessageRecordsRestrictedToOneConversation: conversationDisplayNameForRestrictedMessageRecords,
	}, nil
}

// telegramMessagePeople names no recipients for a message to a group: the
// archive knows who has written there, not who is a member.
func telegramMessagePeople(message store.Message) []*person.PersonRelatedToArchiveRecord {
	if message.FromMe {
		people := []*person.PersonRelatedToArchiveRecord{{
			PersonDisplayName:         "me",
			PersonRoleInArchiveRecord: person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_SENDER,
		}}
		if message.ChatKind == "user" {
			if recipientDisplayName := humanTelegramName(message.ChatName); recipientDisplayName != "" {
				people = append(people, &person.PersonRelatedToArchiveRecord{
					PersonDisplayName:         recipientDisplayName,
					PersonRoleInArchiveRecord: person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_RECIPIENT,
				})
			}
		}
		return people
	}
	people := []*person.PersonRelatedToArchiveRecord{{
		PersonDisplayName:         "me",
		PersonRoleInArchiveRecord: person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_RECIPIENT,
	}}
	if senderDisplayName := messageWho(message); senderDisplayName != "" {
		people = append(people, &person.PersonRelatedToArchiveRecord{
			PersonDisplayName:         senderDisplayName,
			PersonRoleInArchiveRecord: person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_SENDER,
		})
	}
	return people
}

func (c *Crawler) messageFilter(query trawlkit.TrawlerMessageListQuery) (store.MessageFilter, error) {
	filter := store.MessageFilter{
		Limit:    query.MaximumReturnedMessageCount,
		HasMedia: c.messages.HasMedia,
		Pinned:   c.messages.Pinned,
	}
	if !query.After.IsZero() {
		after := query.After
		filter.After = &after
	}
	if !query.Before.IsZero() {
		before := query.Before
		filter.Before = &before
	}
	if c.messages.FromMe && c.messages.FromThem {
		return filter, usageErr(render.OptionsCannotBeUsedTogether("from-me", "from-them"))
	}
	if c.messages.FromMe || c.messages.FromThem {
		v := c.messages.FromMe
		filter.FromMe = &v
	}
	return filter, nil
}
