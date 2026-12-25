package imessage

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/imessage/internal/archive"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/control"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	appID   = "imessage"
	display = "iMessage"
)

type Crawler struct{}

var (
	_ trawlkit.Trawler                               = (*Crawler)(nil)
	_ trawlkit.Updater                               = (*Crawler)(nil)
	_ trawlkit.Searcher                              = (*Crawler)(nil)
	_ trawlkit.WhoMatcher                            = (*Crawler)(nil)
	_ trawlkit.ConversationLister                    = (*Crawler)(nil)
	_ trawlkit.ConversationRecordReferenceRecognizer = (*Crawler)(nil)
	_ trawlkit.TrawlerMessageLister                  = (*Crawler)(nil)
	_ trawlkit.PeopleSnapshotProvider                = (*Crawler)(nil)
	_ trawlkit.CanonicalRecordOpener                 = (*Crawler)(nil)
	_ trawlkit.ArchiveIndexChangeExporter            = (*Crawler)(nil)
)

func New() *Crawler {
	return &Crawler{}
}

func (c *Crawler) RegisteredTrawlerDeclaration() trawlkit.RegisteredTrawlerDeclaration {
	return trawlkit.RegisteredTrawlerDeclaration{
		RegisteredTrawler:            trawlkit.NewRegisteredTrawlerIdentity(appID),
		RegisteredTrawlerCommandName: "imessage",
		RegisteredTrawlerDisplayName: display,
		RegisteredTrawlerPrivacyBoundary: control.Privacy{
			Reads:           "The local Messages database and Apple Contacts. Contacts provides names for message participants. This includes messages, conversations and attachment details.",
			LeavesMachine:   "Nothing. Updates and searches stay on your Mac.",
			NetworkRequests: "None. Updates use only local data.",
		},
		RegisteredTrawlerBranding: &federation.TrawlerBranding{
			SymbolName:              "message.fill",
			AccentColor:             "#34C759",
			BundleIdentifier:        "com.apple.MobileSMS",
			ArtworkBundleIdentifier: "com.apple.MobileSMS",
		},
		SourceFreshnessDependency: federation.SourceFreshnessDependency_SOURCE_FRESHNESS_DEPENDENCY_NONE,
	}
}

func (c *Crawler) ExportArchiveIndexChanges(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	sinceOpaqueCursor string,
	emit func(*indexcontract.ArchiveIndexChangeBatch) error,
) error {
	st := archive.Use(req.OpenedTrawlerArchiveStore)
	conversations, err := st.Chats(ctx, archive.ChatListOptions{})
	if err != nil {
		return fmt.Errorf("read conversations for index: %w", err)
	}
	conversationDisplayNameByChatRowID := make(map[int64]string, len(conversations))
	for _, conversation := range conversations {
		chatRowID, err := strconv.ParseInt(conversation.ChatID, 10, 64)
		if err != nil {
			return fmt.Errorf("read conversation id %q for index: %w", conversation.ChatID, err)
		}
		conversationDisplayNameByChatRowID[chatRowID] = messageRecordConversationDisplayName(conversation)
	}
	return st.ExportArchiveIndexChanges(ctx, sinceOpaqueCursor, archive.IndexedMessageHumanDisplayNames{
		ConversationDisplayNameByChatRowID:        conversationDisplayNameByChatRowID,
		SenderDisplayNameFromContactNameAndHandle: senderDisplayNameFromContactNameAndHandle,
	}, emit)
}

func senderDisplayNameFromContactNameAndHandle(contactDisplayName, handle string) string {
	if name := humanParticipantDisplayIdentity(contactDisplayName); name != "" {
		return name
	}
	return humanParticipantDisplayIdentity(handle)
}

func (*Crawler) LoadTrawlerConfiguration(trawlkit.TrawlerConfigurationFilePath) error {
	return nil
}

func (c *Crawler) Status(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*status.TrawlerStatusResponse, error) {
	trawlerArchiveStatus := &status.TrawlerArchiveStatus{}
	response := &status.TrawlerStatusResponse{TrawlerArchiveStatus: trawlerArchiveStatus}
	if req.OpenedTrawlerArchiveStore == nil {
		return response, nil
	}
	archiveStatus, err := archive.Use(req.OpenedTrawlerArchiveStore).Status(ctx)
	if err != nil {
		// A first update that fails leaves an archive without tables. That is
		// an archive that does not work, not a failure of status.
		_ = req.TrawlerCommandLog.Error("archive_status_unreadable", err)
		return response, nil
	}
	trawlerArchiveStatus.ArchiveContentCountsAfterLastSuccessfullyCompletedUpdate = []*status.ArchiveContentCountAfterLastSuccessfullyCompletedUpdate{
		{ArchiveContentKindName: "messages", ArchiveContentKindDisplayName: "messages", ArchiveContentCount: uint64(archiveStatus.Messages)},
		{ArchiveContentKindName: "conversations", ArchiveContentKindDisplayName: "conversations", ArchiveContentCount: uint64(archiveStatus.Chats)},
	}
	if !archiveStatus.LastUpdateAt.IsZero() {
		trawlerArchiveStatus.LastSuccessfullyCompletedArchiveUpdateTime = timestamppb.New(archiveStatus.LastUpdateAt)
	}
	if archiveStatus.LatestMessageDate > 0 {
		trawlerArchiveStatus.NewestArchivedRecordTime = timestamppb.New(archive.AppleDateTime(archiveStatus.LatestMessageDate))
	}
	trawlerArchiveStatus.TrawlerArchiveCanAnswerCurrentCommands = archiveStatus.Messages == 0 ||
		archiveStatus.ArchiveContainsMessageAvailableThroughConversationCommands
	return response, nil
}

func (c *Crawler) Search(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, query trawlkit.Query) (*search.TrawlerSearchResponse, error) {
	st := archive.Use(req.OpenedTrawlerArchiveStore)
	options := archive.SearchOptions{
		Limit:     query.Limit,
		After:     appleDateOrZero(query.After),
		HasAfter:  !query.After.IsZero(),
		Before:    appleDateOrZero(query.Before),
		HasBefore: !query.Before.IsZero(),
	}
	if resolvedPersonFilter := query.PersonFilter.ResolvedPersonFilter(); resolvedPersonFilter != nil {
		candidate, matched, err := st.ResolveExactPersonFilterIdentifiers(
			ctx,
			resolvedPersonFilter.ExactPersonFilterIdentifiers,
		)
		if err != nil {
			return nil, err
		}
		if !matched {
			return &search.TrawlerSearchResponse{}, nil
		}
		options.Who = &candidate
	}
	page, err := st.SearchPage(ctx, query.Text, options)
	if err != nil {
		return nil, err
	}
	searchMatches := make([]*search.TrawlerSearchMatch, 0, len(page.Items))
	for _, item := range page.Items {
		searchMatches = append(searchMatches, searchMatch(item))
	}
	return &search.TrawlerSearchResponse{
		TrawlerSearchMatchesInDisplayOrder: searchMatches,
		TotalSearchMatches:                 uint64(page.Total),
		MoreSearchMatchesExist:             page.Total > int64(len(searchMatches)),
	}, nil
}

func (c *Crawler) Who(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, personQuery string) (*person.TrawlerPersonMatchResponse, error) {
	st := archive.Use(req.OpenedTrawlerArchiveStore)
	candidates, err := st.ResolveWho(ctx, personQuery)
	if err != nil {
		return nil, err
	}
	out := make([]*person.TrawlerPersonMatchCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		out = append(out, whoCandidate(candidate))
	}
	return &person.TrawlerPersonMatchResponse{PersonMatchCandidates: out}, nil
}

func (c *Crawler) PeopleSnapshot(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*person.TrawlerPeopleSnapshot, error) {
	st := archive.Use(req.OpenedTrawlerArchiveStore)
	contacts, err := st.ExportContacts(ctx)
	if err != nil {
		return nil, err
	}
	return &person.TrawlerPeopleSnapshot{TrawlerPersonIdentities: contacts}, nil
}

func whoCandidate(candidate archive.WhoCandidate) *person.TrawlerPersonMatchCandidate {
	personMatchCandidate := &person.TrawlerPersonMatchCandidate{
		PersonDisplayName: strings.Join(strings.Fields(candidate.Who), " "),
		PersonMatchFactsFromTrawlers: []*person.PersonMatchFactsFromTrawler{{
			RegisteredTrawler: trawlkit.NewRegisteredTrawlerIdentity(appID),
			ExactPersonFilterIdentifiersObservedByTrawlerArchive: trawlkit.NewExactPersonFilterIdentifiers(candidate.Identifiers),
			PersonDisplayNamesObservedByTrawlerArchive:           []string{candidate.Who},
		}},
	}
	if !candidate.LastSeen.IsZero() {
		personMatchCandidate.LatestMatchingArchiveRecordTime = timestamppb.New(candidate.LastSeen)
	}
	if candidate.Messages > 0 {
		personMatchCandidate.MessageCountInvolvingPerson = uint64(candidate.Messages)
	}
	return personMatchCandidate
}

func searchMatch(item archive.SearchResult) *search.TrawlerSearchMatch {
	searchMatchPresentation := &search.SearchMatchPresentation{
		MatchingRecordKindDisplayName: "message",
	}
	if !item.Time.IsZero() {
		searchMatchPresentation.MatchingRecordAssociatedTime = &presentation.ArchiveRecordAssociatedTimeForDisplay{
			ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_ExactTime{ExactTime: timestamppb.New(item.Time)},
		}
	}
	if senderDisplayName := messageSearchSenderDisplayIdentity(item.FromMe, item.SenderLabel); senderDisplayName != "" {
		searchMatchPresentation.PeopleRelatedToMatchingRecord = append(
			searchMatchPresentation.PeopleRelatedToMatchingRecord,
			trawlkit.NewPersonRelatedToSearchMatchingRecord(
				senderDisplayName,
				person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_SENDER,
			),
		)
	}
	if item.FromMe {
		for _, recipientDisplayName := range messageSearchRecipientDisplayIdentities(item) {
			searchMatchPresentation.PeopleRelatedToMatchingRecord = append(
				searchMatchPresentation.PeopleRelatedToMatchingRecord,
				trawlkit.NewPersonRelatedToSearchMatchingRecord(
					recipientDisplayName,
					person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_RECIPIENT,
				),
			)
		}
	} else {
		searchMatchPresentation.PeopleRelatedToMatchingRecord = append(
			searchMatchPresentation.PeopleRelatedToMatchingRecord,
			trawlkit.NewPersonRelatedToSearchMatchingRecord(
				"me",
				person.PersonRoleInArchiveRecord_PERSON_ROLE_IN_ARCHIVE_RECORD_RECIPIENT,
			),
		)
	}
	if conversationName := messageSearchConversationName(item); conversationName != "" {
		searchMatchPresentation.DigitalContainerNamesNearestToBroadest = []string{conversationName}
	}
	matchingMessageText := trawlkit.NewSearchMatchTextFieldFromFTS5TextRuns("Message", item.MatchingTextRuns)
	if matchingMessageText == nil {
		matchingMessageText = trawlkit.NewSearchMatchTextFieldWithoutSearchQueryMatch("Message", outputField(searchSnippet(item)))
	}
	if matchingMessageText != nil {
		searchMatchPresentation.SearchMatchTextFieldsInDisplayOrder = []*search.SearchMatchTextField{matchingMessageText}
	}
	return &search.TrawlerSearchMatch{
		CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(
			archive.MessageRef(item.MessageID),
		),
		RecordAnchor:            trawlkit.NewRecordAnchorIdentifier(trawlkit.MatchAnchorID),
		SearchMatchPresentation: searchMatchPresentation,
	}
}

func messageSearchSenderDisplayIdentity(messageIsFromMe bool, senderLabel string) string {
	if messageIsFromMe {
		return "me"
	}
	return humanParticipantDisplayIdentity(senderLabel)
}

func messageSearchRecipientDisplayIdentities(item archive.SearchResult) []string {
	chat := archive.ChatSummary{
		ChatID:                            item.ChatID,
		Title:                             item.ChatTitle,
		Kind:                              item.ChatKind,
		ParticipantCount:                  item.ChatParticipantCount,
		ConversationParticipantIdentities: item.ChatConversationParticipantIdentities,
	}
	return conversationParticipantDisplayIdentities(chat)
}

func messageSearchConversationName(item archive.SearchResult) string {
	chat := archive.ChatSummary{
		ChatID:                            item.ChatID,
		Title:                             item.ChatTitle,
		Kind:                              item.ChatKind,
		ParticipantCount:                  item.ChatParticipantCount,
		ConversationParticipantIdentities: item.ChatConversationParticipantIdentities,
	}
	if title := conversationListTitle(chat); title != "" {
		return outputField(title)
	}
	if chat.Kind == "group" {
		return ""
	}
	participantDisplayIdentities := conversationParticipantDisplayIdentities(chat)
	if len(participantDisplayIdentities) == 1 {
		return outputField(participantDisplayIdentities[0])
	}
	return ""
}

func appleDateOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return archive.AppleDateFromTime(t)
}

func (c *Crawler) CountPersonMessages(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, request *person.ExactPersonMessageCountRequest) (*person.ExactPersonMessageCountResponse, error) {
	st := archive.Use(req.OpenedTrawlerArchiveStore)
	messageCount, err := st.CountPersonMessages(ctx, request.GetExactPersonFilterIdentifiers())
	if err != nil {
		return nil, err
	}
	return &person.ExactPersonMessageCountResponse{MessageCountInvolvingPerson: messageCount}, nil
}

func (*Crawler) CanonicalRecordReferenceNamesConversation(canonicalRecordReference *trawlkit.CanonicalArchiveRecordReference) bool {
	return strings.HasPrefix(trawlkit.CanonicalArchiveRecordReferenceText(canonicalRecordReference), archive.ChatRefPrefix)
}
