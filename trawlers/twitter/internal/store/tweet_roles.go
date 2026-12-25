package store

import (
	"context"
	"strings"
)

// tweetRolesMostTellingFirst are the reasons the archive holds a tweet.
var tweetRolesMostTellingFirst = []struct{ role, label string }{
	{"authored", "Authored"},
	{"bookmark", "Bookmark"},
	{"mention", "Mention"},
	{"like", "Like"},
	{"reply_context", "Reply context"},
}

// ArchivedTweetRoleLabels say why the archive holds a tweet.
func ArchivedTweetRoleLabels(roles []string, tweetText string) []string {
	var labels []string
	for _, known := range tweetRolesMostTellingFirst {
		for _, role := range roles {
			if role != known.role {
				continue
			}
			if role == "authored" && strings.HasPrefix(tweetText, "RT @") {
				labels = append(labels, "Repost")
				continue
			}
			labels = append(labels, known.label)
		}
	}
	return labels
}

func mostTellingTweetRole(roles []string) string {
	for _, known := range tweetRolesMostTellingFirst {
		for _, role := range roles {
			if role == known.role {
				return role
			}
		}
	}
	return ""
}

func (s *Store) rolesByTweet(ctx context.Context) (map[string][]string, error) {
	rows, err := s.db.QueryContext(ctx, `select tweet_id, role from tweet_roles`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	rolesByTweet := map[string][]string{}
	for rows.Next() {
		var tweetID, role string
		if err := rows.Scan(&tweetID, &role); err != nil {
			return nil, err
		}
		rolesByTweet[tweetID] = append(rolesByTweet[tweetID], role)
	}
	return rolesByTweet, rows.Err()
}
