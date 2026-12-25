package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// LinkedTweet is a post another post quotes or answers, or an answer to it.
type LinkedTweet struct {
	ID           string
	CreatedAt    time.Time
	AuthorID     string
	AuthorHandle string
	AuthorName   string
	// TextWithExpandedLinks has its t.co links replaced where X said where
	// they lead.
	TextWithExpandedLinks string
	ArchivedInThisArchive bool
}

func linkedArchivedTweet(tweet Tweet) LinkedTweet {
	return LinkedTweet{
		ID:                    tweet.ID,
		CreatedAt:             tweet.CreatedAt,
		AuthorID:              tweet.AuthorID,
		AuthorHandle:          tweet.AuthorHandle,
		AuthorName:            tweet.AuthorName,
		TextWithExpandedLinks: TweetTextWithExpandedLinks(tweet),
		ArchivedInThisArchive: true,
	}
}

func (t LinkedTweet) PublicURL() string { return PublicPostURL(t.AuthorHandle, t.ID) }

// PublicPostURL is a post's address on x.com. X finds a post by its ID alone,
// so the address also works when the author is unknown.
func PublicPostURL(authorHandle, tweetID string) string {
	authorHandle = strings.TrimPrefix(strings.TrimSpace(authorHandle), "@")
	if authorHandle == "" {
		authorHandle = "i"
	}
	return "https://x.com/" + authorHandle + "/status/" + tweetID
}

type MediaAttachmentKind string

const (
	MediaAttachmentPicture         MediaAttachmentKind = "photo"
	MediaAttachmentVideo           MediaAttachmentKind = "video"
	MediaAttachmentAnimatedPicture MediaAttachmentKind = "animated_gif"
)

type MediaAttachment struct {
	Kind MediaAttachmentKind
	URL  string
}

// TweetLinkedContent is what a tweet's stored X payload says about the
// links in its text, its pictures and videos, and the post it quotes.
type TweetLinkedContent struct {
	ExpandedURLByShortenedURL map[string]string
	MediaAttachments          []MediaAttachment
	QuotedTweetFromPayload    *LinkedTweet
}

// storedXTweetPayload covers the three payload shapes the archive keeps:
// X web GraphQL results, API v2 tweets and imported archive posts.
type storedXTweetPayload struct {
	Entities           xURLEntities            `json:"entities"`
	Legacy             xGraphQLTweetLegacy     `json:"legacy"`
	QuotedStatusResult xGraphQLTweetResultSlot `json:"quoted_status_result"`
	// NoteTweet is the whole text of a long post, with links of its own.
	NoteTweet struct {
		NoteTweetResults struct {
			Result struct {
				EntitySet xURLEntities `json:"entity_set"`
			} `json:"result"`
		} `json:"note_tweet_results"`
	} `json:"note_tweet"`
	QuotedTweet *importedQuotedTweet `json:"quotedTweet"`
	Media       []struct {
		Kind MediaAttachmentKind `json:"type"`
		URL  string              `json:"url"`
	} `json:"media"`
}

type xURLEntities struct {
	URLs  []xURLEntity   `json:"urls"`
	Media []xMediaEntity `json:"media"`
}

type xMediaEntity struct {
	xURLEntity
	Kind       MediaAttachmentKind `json:"type"`
	PictureURL string              `json:"media_url_https"`
	VideoInfo  struct {
		Variants []struct {
			Bitrate int    `json:"bitrate"`
			URL     string `json:"url"`
		} `json:"variants"`
	} `json:"video_info"`
}

// attachment prefers the best video file to the still picture that stands for
// it. X gives streaming playlists no bitrate.
func (m xMediaEntity) attachment() MediaAttachment {
	attachment := MediaAttachment{Kind: m.Kind, URL: m.PictureURL}
	bestBitrate := -1
	for _, variant := range m.VideoInfo.Variants {
		if strings.Contains(variant.URL, ".mp4") && variant.Bitrate > bestBitrate {
			attachment.URL, bestBitrate = variant.URL, variant.Bitrate
		}
	}
	return attachment
}

type xURLEntity struct {
	ShortenedURL string `json:"url"`
	ExpandedURL  string `json:"expanded_url"`
}

type xGraphQLTweetLegacy struct {
	FullText         string       `json:"full_text"`
	Entities         xURLEntities `json:"entities"`
	ExtendedEntities xURLEntities `json:"extended_entities"`
}

type xGraphQLTweetResultSlot struct {
	Result *xGraphQLTweetResult `json:"result"`
}

type xGraphQLTweetResult struct {
	RestID string              `json:"rest_id"`
	Core   xGraphQLTweetCore   `json:"core"`
	Legacy xGraphQLTweetLegacy `json:"legacy"`
	// TweetWithVisibilityResults wraps the post one level down.
	Tweet *xGraphQLTweetResult `json:"tweet"`
}

type xGraphQLTweetCore struct {
	UserResults struct {
		Result struct {
			Core   xGraphQLUserNames `json:"core"`
			Legacy xGraphQLUserNames `json:"legacy"`
		} `json:"result"`
	} `json:"user_results"`
}

type xGraphQLUserNames struct {
	ScreenName string `json:"screen_name"`
	Name       string `json:"name"`
}

type importedQuotedTweet struct {
	ID     string `json:"id"`
	Text   string `json:"text"`
	Author struct {
		Username string `json:"username"`
		Name     string `json:"name"`
	} `json:"author"`
}

// ReadTweetLinkedContent reads the link targets and quoted post that X
// stored with a tweet. A payload it cannot read gives no links.
func ReadTweetLinkedContent(rawJSON string) TweetLinkedContent {
	content := TweetLinkedContent{ExpandedURLByShortenedURL: map[string]string{}}
	if strings.TrimSpace(rawJSON) == "" {
		return content
	}
	var payload storedXTweetPayload
	if err := json.Unmarshal([]byte(rawJSON), &payload); err != nil {
		return content
	}
	content.addURLEntities(payload.Entities)
	content.addURLEntities(payload.Legacy.Entities)
	content.addURLEntities(payload.Legacy.ExtendedEntities)
	content.addURLEntities(payload.NoteTweet.NoteTweetResults.Result.EntitySet)
	for _, media := range payload.Legacy.ExtendedEntities.Media {
		content.MediaAttachments = append(content.MediaAttachments, media.attachment())
	}
	for _, media := range payload.Media {
		content.MediaAttachments = append(content.MediaAttachments, MediaAttachment{Kind: media.Kind, URL: media.URL})
	}
	if quoted := payload.QuotedStatusResult.Result; quoted != nil {
		if quoted.Tweet != nil {
			quoted = quoted.Tweet
		}
		content.addURLEntities(quoted.Legacy.Entities)
		names := quoted.Core.UserResults.Result.Core
		if names.ScreenName == "" {
			names = quoted.Core.UserResults.Result.Legacy
		}
		if quoted.RestID != "" {
			content.QuotedTweetFromPayload = &LinkedTweet{
				ID:                    quoted.RestID,
				AuthorHandle:          names.ScreenName,
				AuthorName:            names.Name,
				TextWithExpandedLinks: content.ExpandShortenedURLs(quoted.Legacy.FullText),
			}
		}
	}
	if imported := payload.QuotedTweet; imported != nil && imported.ID != "" {
		content.QuotedTweetFromPayload = &LinkedTweet{
			ID:                    imported.ID,
			AuthorHandle:          imported.Author.Username,
			AuthorName:            imported.Author.Name,
			TextWithExpandedLinks: content.ExpandShortenedURLs(imported.Text),
		}
	}
	return content
}

func (c TweetLinkedContent) addURLEntities(entities xURLEntities) {
	links := entities.URLs
	for _, media := range entities.Media {
		links = append(links, media.xURLEntity)
	}
	for _, entity := range links {
		shortened := strings.TrimSpace(entity.ShortenedURL)
		expanded := strings.TrimSpace(entity.ExpandedURL)
		if strings.HasPrefix(shortened, "https://t.co/") && expanded != "" {
			c.ExpandedURLByShortenedURL[shortened] = expanded
		}
	}
}

// ExpandShortenedURLs replaces each t.co link whose target X stored.
func (c TweetLinkedContent) ExpandShortenedURLs(text string) string {
	if len(c.ExpandedURLByShortenedURL) == 0 || !strings.Contains(text, "https://t.co/") {
		return text
	}
	fields := strings.Fields(text)
	replacements := make([]string, 0, len(c.ExpandedURLByShortenedURL)*2)
	for _, field := range fields {
		if expanded, ok := c.ExpandedURLByShortenedURL[field]; ok {
			replacements = append(replacements, field, expanded)
		}
	}
	if len(replacements) == 0 {
		return text
	}
	return strings.NewReplacer(replacements...).Replace(text)
}

// TweetTextWithExpandedLinks is the tweet text with stored link targets.
func TweetTextWithExpandedLinks(tweet Tweet) string {
	return ReadTweetLinkedContent(tweet.RawJSON).ExpandShortenedURLs(tweet.Text)
}

// quotedTweetOf returns the post a tweet quotes: the archived post when the
// archive holds it, otherwise what X stored with the quoting tweet.
func (s *Store) quotedTweetOf(ctx context.Context, tweet Tweet) (*LinkedTweet, error) {
	quotedID := strings.TrimSpace(tweet.QuotedTweetID)
	if quotedID == "" {
		return nil, nil
	}
	archived, err := s.archivedQuotedTweets(ctx, `where t.id = ?`, quotedID)
	if err != nil {
		return nil, err
	}
	if quoted, ok := archived[quotedID]; ok {
		return &quoted, nil
	}
	if quoted := ReadTweetLinkedContent(tweet.RawJSON).QuotedTweetFromPayload; quoted != nil && quoted.ID == quotedID {
		return quoted, nil
	}
	return nil, nil
}

func (s *Store) archivedQuotedTweets(ctx context.Context, where string, args ...any) (map[string]LinkedTweet, error) {
	rows, err := s.db.QueryContext(ctx, `select `+tweetSelectColumns("t")+` from tweets t `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	quotedTweets := map[string]LinkedTweet{}
	for rows.Next() {
		tweet, err := scanTweet(rows)
		if err != nil {
			return nil, err
		}
		quotedTweets[tweet.ID] = linkedArchivedTweet(tweet)
	}
	return quotedTweets, rows.Err()
}
