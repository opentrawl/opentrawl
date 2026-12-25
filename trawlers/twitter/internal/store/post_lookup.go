package store

import (
	"context"
	"database/sql"
	"time"
)

// PostsToLookUpOnX returns the newest posts whose archived copy X can improve.
// The owner's posts and bookmarks are looked up once when they were archived
// without counts or without the body of an X Article. The owner's posts are
// looked up again when their counts are due, which is when a post has doubled
// in age since they were read. A new post is due every update and an old one
// about once a year.
func (s *Store) PostsToLookUpOnX(ctx context.Context, now time.Time, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
select distinct t.id, t.created_at
from tweet_roles r
join tweets t on t.id = r.tweet_id
left join tweet_lookups lookup on lookup.tweet_id = t.id
where r.role in ('authored', 'bookmark')
and coalesce(lookup.shown_by_x, 1) = 1
and (
	(lookup.tweet_id is null and (
		coalesce(t.metrics_fetched_at, '') = ''
		or ((instr(t.raw_json, 'x.com/i/article/') or instr(t.raw_json, '"article_results"')) and not instr(t.raw_json, '"content_state"'))
	))
	or (r.role = 'authored' and t.text not like 'RT @%'
		and julianday(?) - julianday(t.metrics_fetched_at) >= julianday(t.metrics_fetched_at) - julianday(t.created_at))
)
order by t.created_at desc
limit ?`, formatUTC(now), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id, createdAt string
		if err := rows.Scan(&id, &createdAt); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// TweetLookup records that X was asked for a tweet by its ID.
type TweetLookup struct {
	TweetID  string
	ShownByX bool
}

func upsertTweetLookups(ctx context.Context, tx *sql.Tx, lookups []TweetLookup, now time.Time) error {
	for _, lookup := range lookups {
		if _, err := tx.ExecContext(ctx, `insert into tweet_lookups(tweet_id, looked_up_at, shown_by_x) values(?, ?, ?)
on conflict(tweet_id) do update set looked_up_at = excluded.looked_up_at, shown_by_x = excluded.shown_by_x`,
			lookup.TweetID, formatUTC(now), boolInt(lookup.ShownByX)); err != nil {
			return err
		}
	}
	return nil
}

// refreshCountsOfArchivedTweets updates counts and returns the tweets
// that are not archived with counts yet. A tweet's words never change under one ID, and a
// timeline can hold less of it than the archive does.
func refreshCountsOfArchivedTweets(ctx context.Context, tx *sql.Tx, tweets []Tweet) ([]Tweet, error) {
	var tweetsToArchive []Tweet
	for _, tweet := range tweets {
		result, err := tx.ExecContext(ctx, `update tweets set
like_count = ?, retweet_count = ?, reply_count = ?, view_count = max(view_count, ?), quote_count = ?, bookmark_count = ?, metrics_fetched_at = ?
where id = ? and coalesce(metrics_fetched_at, '') <> ''`,
			tweet.LikeCount, tweet.RetweetCount, tweet.ReplyCount, tweet.ViewCount, tweet.QuoteCount, tweet.BookmarkCount,
			formatUTC(tweet.MetricsFetchedAt), tweet.ID)
		if err != nil {
			return nil, err
		}
		refreshed, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if refreshed == 0 {
			tweetsToArchive = append(tweetsToArchive, tweet)
		}
	}
	return tweetsToArchive, nil
}
