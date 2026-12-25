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
		DetailDisplayName:    "Post",
		FieldsInDisplayOrder: withoutEmptyFields(fields),
		DetailFooterText:     archivedRepliesText(opened, ownerAuthorID),
	}
	if tweet.AuthorName != "" || tweet.AuthorHandle != "" {
		detail.DetailDisplayName = humanName(store.DisplayName(tweet.AuthorName, tweet.AuthorHandle), tweet.AuthorID, ownerAuthorID)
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

func archivedRepliesText(opened store.OpenedTweet, ownerAuthorID string) string {
	if len(opened.Replies) == 0 {
		return ""
	}
	replies := []string{"Archived replies, oldest first:"}
	for _, reply := range opened.Replies {
		replies = append(replies, linkedPostText(reply, ownerAuthorID)+"\n"+reply.PublicURL())
	}
	if opened.ReplyCountNotShown > 0 {
		replies = append(replies, render.FormatInteger(int64(opened.ReplyCountNotShown))+" later archived replies are not shown.")
	}
	return strings.Join(replies, "\n\n")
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
