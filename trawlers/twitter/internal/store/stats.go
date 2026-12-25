package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type StatsWindow struct {
	AllTime  bool
	Duration time.Duration
}

type StatsFilter struct {
	Window StatsWindow
	Metric TweetStatsRankingMetric
	Limit  int
}

// TweetStatsRankingMetric is one of the counts a ranking can sort by.
type TweetStatsRankingMetric struct {
	Name    string
	column  string
	CountOf func(Tweet) int64
}

var (
	TweetLikesRankingMetric = TweetStatsRankingMetric{"likes", "t.like_count", func(t Tweet) int64 { return t.LikeCount }}
	TweetViewsRankingMetric = TweetStatsRankingMetric{"views", "t.view_count", func(t Tweet) int64 { return t.ViewCount }}

	tweetStatsRankingMetrics = []TweetStatsRankingMetric{
		TweetLikesRankingMetric,
		TweetViewsRankingMetric,
		{"retweets", "t.retweet_count", func(t Tweet) int64 { return t.RetweetCount }},
		{"replies", "t.reply_count", func(t Tweet) int64 { return t.ReplyCount }},
		{"bookmarks", "t.bookmark_count", func(t Tweet) int64 { return t.BookmarkCount }},
	}
)

func TweetStatsRankingMetricNames() []string {
	names := make([]string, 0, len(tweetStatsRankingMetrics))
	for _, metric := range tweetStatsRankingMetrics {
		names = append(names, metric.Name)
	}
	return names
}

func ParseTweetStatsRankingMetric(value string) (TweetStatsRankingMetric, error) {
	for _, metric := range tweetStatsRankingMetrics {
		if strings.TrimSpace(value) == metric.Name {
			return metric, nil
		}
	}
	return TweetStatsRankingMetric{}, fmt.Errorf("unknown tweet stats ranking metric %q", value)
}

// StatsResult ranks the owner's own posts and replies. Counts on liked or
// bookmarked posts belong to their authors, and counts on a repost to the
// original.
type StatsResult struct {
	Tweets        []Tweet
	Population    int
	CountsMissing int
}

func (s *Store) Stats(ctx context.Context, filter StatsFilter) (StatsResult, error) {
	whereClause := "t.id in (select tweet_id from tweet_roles where role = 'authored') and t.text not like 'RT @%'"
	var whereArgs []any
	if !filter.Window.AllTime {
		whereClause = "t.created_at >= ? and " + whereClause
		whereArgs = append(whereArgs, formatUTC(time.Now().Add(-filter.Window.Duration)))
	}
	var result StatsResult
	if err := s.db.QueryRowContext(ctx, `select count(*), count(*) - count(nullif(t.metrics_fetched_at, ''))
from tweets t
where `+whereClause, whereArgs...).Scan(&result.Population, &result.CountsMissing); err != nil {
		return StatsResult{}, err
	}
	rows, err := s.db.QueryContext(ctx, `select `+tweetSelectColumns("t")+` from tweets t
where `+whereClause+`
order by coalesce(t.metrics_fetched_at, '') = '', `+filter.Metric.column+` desc, t.created_at desc, t.id desc
limit ?`, append(whereArgs, filter.Limit)...)
	if err != nil {
		return StatsResult{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		tweet, err := scanTweet(rows)
		if err != nil {
			return StatsResult{}, err
		}
		result.Tweets = append(result.Tweets, tweet)
	}
	return result, rows.Err()
}
