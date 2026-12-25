package twitter

import (
	"slices"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/twitter/internal/store"
)

func openedPostDetailPresentation(opened store.OpenedTweet, ownerAuthorID string) *presentation.TrawlerSpecificCommandDetailPresentation {
	tweet := opened.Tweet
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Time", FieldValue: twitterPresentationExactTimeValue(tweet.CreatedAt)},
		twitterDetailTextField("On X", store.PublicPostURL(tweet.AuthorHandle, tweet.ID)),
		twitterDetailTextField("Archived as", strings.Join(store.ArchivedTweetRoleLabels(opened.Roles, tweet.Text), ", ")),
	}
	if repliedTo := opened.RepliedTo; repliedTo != nil {
		fields = append(fields, linkedPostFields("Replying to", "Replied-to post", *repliedTo, ownerAuthorID)...)
	}
	for _, count := range []struct {
		fieldDisplayName string
		count            int64
	}{
		{"Likes", tweet.LikeCount},
		{"Reposts", tweet.RetweetCount},
		{"Replies", tweet.ReplyCount},
		{"Quotes", tweet.QuoteCount},
		{"Bookmarks", tweet.BookmarkCount},
		{"Views", tweet.ViewCount},
	} {
		if count.count != 0 {
			fields = append(fields, twitterDetailUnsignedCountField(count.fieldDisplayName, count.count))
		}
	}
	fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
		FieldDisplayName: "Counts as of", FieldValue: twitterPresentationExactTimeValue(tweet.MetricsFetchedAt),
	})
	if quoted := opened.Quoted; quoted != nil {
		fields = append(fields, linkedPostFields("Quoting", "Quoted post", *quoted, ownerAuthorID)...)
	}
	for _, attachment := range store.ReadTweetLinkedContent(tweet.RawJSON).MediaAttachments {
		fields = append(fields, twitterDetailTextField(mediaAttachmentLabel(attachment.Kind), attachment.URL))
	}

	detail := &presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:            postAuthorTitle(tweet.AuthorName, tweet.AuthorHandle, tweet.AuthorID, ownerAuthorID),
		FieldsInDisplayOrder:         withoutEmptyFields(fields),
		RelatedRecordsHeading:        archivedRepliesHeading(opened),
		RelatedRecordsInDisplayOrder: archivedReplies(opened, ownerAuthorID),
	}
	if text := strings.TrimSpace(store.TweetTextWithExpandedLinks(tweet)); text != "" {
		detail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{BodyText: text}
		detail.BodyAnchor = trawlkit.NewRecordAnchorIdentifier(trawlkit.MatchAnchorID)
	} else {
		detail.DetailDisplayNameAnchor = trawlkit.NewRecordAnchorIdentifier(trawlkit.MatchAnchorID)
	}
	return detail
}

// withoutEmptyFields leaves out what the archive does not know, such as the age
// of counts nobody read. The Mac app rejects a record with an empty field.
func withoutEmptyFields(fields []*presentation.TrawlerSpecificCommandDetailPresentationField) []*presentation.TrawlerSpecificCommandDetailPresentationField {
	return slices.DeleteFunc(fields, func(field *presentation.TrawlerSpecificCommandDetailPresentationField) bool {
		text, isText := field.GetFieldValue().GetTypedValue().(*presentation.TrawlerSpecificCommandPresentationValue_Text)
		return field.GetFieldValue().GetTypedValue() == nil || (isText && text.Text == "")
	})
}

// linkedPostFields show a post this one answers or quotes, and the link that
// opens it here when it is archived and on X when it is not.
func linkedPostFields(textLabel, linkLabel string, linked store.LinkedTweet, ownerAuthorID string) []*presentation.TrawlerSpecificCommandDetailPresentationField {
	link := twitterPresentationTextValue(linked.PublicURL())
	if linked.ArchivedInThisArchive {
		link = twitterPresentationCanonicalRecordReferenceValue(store.TweetRef(linked.ID))
	}
	return []*presentation.TrawlerSpecificCommandDetailPresentationField{
		twitterDetailTextField(textLabel, linkedPostText(linked, ownerAuthorID)),
		{FieldDisplayName: linkLabel, FieldValue: link},
	}
}

func linkedPostText(linked store.LinkedTweet, ownerAuthorID string) string {
	text := strings.TrimSpace(linked.TextWithExpandedLinks)
	if linked.AuthorName == "" && linked.AuthorHandle == "" {
		return text
	}
	return humanName(store.DisplayName(linked.AuthorName, linked.AuthorHandle), linked.AuthorID, ownerAuthorID) + ": " + text
}

func archivedRepliesHeading(opened store.OpenedTweet) string {
	if len(opened.Replies) == 0 {
		return ""
	}
	if opened.ReplyCountNotShown == 0 {
		return "Archived replies, oldest first:"
	}
	return "Archived replies, oldest " + render.FormatInteger(int64(len(opened.Replies))) +
		" of " + render.FormatInteger(int64(len(opened.Replies)+opened.ReplyCountNotShown)) + ":"
}

func archivedReplies(opened store.OpenedTweet, ownerAuthorID string) []*presentation.TrawlerSpecificCommandDetailPresentation {
	replies := make([]*presentation.TrawlerSpecificCommandDetailPresentation, 0, len(opened.Replies))
	for _, reply := range opened.Replies {
		replies = append(replies, &presentation.TrawlerSpecificCommandDetailPresentation{
			DetailDisplayName: postAuthorTitle(reply.AuthorName, reply.AuthorHandle, reply.AuthorID, ownerAuthorID),
			FieldsInDisplayOrder: withoutEmptyFields([]*presentation.TrawlerSpecificCommandDetailPresentationField{
				{FieldDisplayName: "Time", FieldValue: twitterPresentationExactTimeValue(reply.CreatedAt)},
				{FieldDisplayName: "Link", FieldValue: twitterPresentationCanonicalRecordReferenceValue(store.TweetRef(reply.ID))},
				twitterDetailTextField("On X", reply.PublicURL()),
			}),
			Body: &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{BodyText: strings.TrimSpace(reply.TextWithExpandedLinks)},
		})
	}
	return replies
}

func postAuthorTitle(authorName, authorHandle, authorID, ownerAuthorID string) string {
	if authorName == "" && authorHandle == "" {
		return "Post"
	}
	return humanName(store.DisplayName(authorName, authorHandle), authorID, ownerAuthorID)
}

func mediaAttachmentLabel(kind store.MediaAttachmentKind) string {
	switch kind {
	case store.MediaAttachmentVideo:
		return "Video"
	case store.MediaAttachmentAnimatedPicture:
		return "GIF"
	default:
		return "Picture"
	}
}
