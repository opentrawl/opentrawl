package xweb

import (
	"encoding/json"
	"strings"
	"unicode/utf16"
)

// graphqlArticleHolder wraps an X Article under one key in timelines and
// another in post lookups.
type graphqlArticleHolder struct {
	ArticleResults struct {
		Result *graphqlArticle `json:"result"`
	} `json:"article_results"`
	Article *graphqlArticle `json:"article"`
}

type graphqlArticle struct {
	Title         string                  `json:"title"`
	PreviewText   string                  `json:"preview_text"`
	ContentState  *graphqlArticleContent  `json:"content_state"`
	MediaEntities []graphqlArticlePicture `json:"media_entities"`
}

type graphqlArticlePicture struct {
	MediaID   string `json:"media_id"`
	MediaInfo struct {
		OriginalImageURL string `json:"original_img_url"`
		PreviewImage     struct {
			OriginalImageURL string `json:"original_img_url"`
		} `json:"preview_image"`
	} `json:"media_info"`
}

// graphqlArticleContent is the Draft.js document of an X Article.
type graphqlArticleContent struct {
	Blocks    []graphqlArticleBlock `json:"blocks"`
	EntityMap []struct {
		Key   string               `json:"key"`
		Value graphqlArticleEntity `json:"value"`
	} `json:"entityMap"`
}

type graphqlArticleBlock struct {
	Text         string `json:"text"`
	Type         string `json:"type"`
	EntityRanges []struct {
		Key    json.Number `json:"key"`
		Offset int         `json:"offset"`
		Length int         `json:"length"`
	} `json:"entityRanges"`
}

type graphqlArticleEntity struct {
	Type string `json:"type"`
	Data struct {
		URL        string `json:"url"`
		Caption    string `json:"caption"`
		Markdown   string `json:"markdown"`
		TweetID    string `json:"tweetId"`
		MediaItems []struct {
			MediaID string `json:"mediaId"`
		} `json:"mediaItems"`
	} `json:"data"`
}

func (h *graphqlArticleHolder) article() *graphqlArticle {
	if h == nil {
		return nil
	}
	if h.Article != nil {
		return h.Article
	}
	return h.ArticleResults.Result
}

func (a *graphqlArticle) text() string {
	if a == nil {
		return ""
	}
	if a.ContentState == nil {
		return strings.TrimSpace(a.Title + "\n\n" + a.PreviewText)
	}
	entities := make(map[string]graphqlArticleEntity, len(a.ContentState.EntityMap))
	for _, entity := range a.ContentState.EntityMap {
		entities[entity.Key] = entity.Value
	}
	pictureURLs := make(map[string]string, len(a.MediaEntities))
	for _, picture := range a.MediaEntities {
		pictureURLs[picture.MediaID] = firstNonEmptyString(picture.MediaInfo.OriginalImageURL, picture.MediaInfo.PreviewImage.OriginalImageURL)
	}
	paragraphs := []string{strings.TrimSpace(a.Title)}
	for _, block := range a.ContentState.Blocks {
		paragraph := strings.TrimSpace(block.textWithLinkTargets(entities))
		if paragraph != "" && strings.HasSuffix(block.Type, "-list-item") {
			paragraph = "- " + paragraph
		}
		if block.Type == "atomic" {
			paragraph = block.embeddedContent(entities, pictureURLs)
		}
		if paragraph != "" {
			paragraphs = append(paragraphs, paragraph)
		}
	}
	return strings.TrimSpace(strings.Join(paragraphs, "\n\n"))
}

// textWithLinkTargets writes the address after the words of each link.
// Draft.js counts offsets in UTF-16 units.
func (b graphqlArticleBlock) textWithLinkTargets(entities map[string]graphqlArticleEntity) string {
	units := utf16.Encode([]rune(b.Text))
	addressAfterUnit := map[int]string{}
	for _, entityRange := range b.EntityRanges {
		address := entities[entityRange.Key.String()].Data.URL
		end := entityRange.Offset + entityRange.Length
		if address == "" || entityRange.Offset < 0 || end > len(units) || strings.Contains(b.Text, address) {
			continue
		}
		addressAfterUnit[end] = " (" + address + ")"
	}
	var text strings.Builder
	start := 0
	for end := 0; end <= len(units); end++ {
		if address, linkEndsHere := addressAfterUnit[end]; linkEndsHere {
			text.WriteString(string(utf16.Decode(units[start:end])) + address)
			start = end
		}
	}
	text.WriteString(string(utf16.Decode(units[start:])))
	return text.String()
}

// embeddedContent is the picture, code or post that stands between two
// paragraphs.
func (b graphqlArticleBlock) embeddedContent(entities map[string]graphqlArticleEntity, pictureURLs map[string]string) string {
	var parts []string
	for _, entityRange := range b.EntityRanges {
		data := entities[entityRange.Key.String()].Data
		parts = append(parts, data.Caption, data.Markdown)
		for _, item := range data.MediaItems {
			parts = append(parts, pictureURLs[item.MediaID])
		}
		if data.TweetID != "" {
			parts = append(parts, "https://x.com/i/status/"+data.TweetID)
		}
	}
	written := parts[:0]
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			written = append(written, part)
		}
	}
	return strings.Join(written, "\n")
}
