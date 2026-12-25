package store

import (
	"context"
	"errors"
)

const openedTweetReplyLimit = 50

// OpenedTweet is a post with the posts around it.
type OpenedTweet struct {
	Tweet     Tweet
	Roles     []string
	RepliedTo *LinkedTweet
	Quoted    *LinkedTweet
	// Replies are the archived replies, oldest first.
	Replies            []LinkedTweet
	ReplyCountNotShown int
}

func (s *Store) OpenTweet(ctx context.Context, id string) (OpenedTweet, error) {
	tweet, err := s.tweetByID(ctx, id)
	if err != nil {
		return OpenedTweet{}, err
	}
	opened := OpenedTweet{Tweet: tweet}
	if opened.Roles, err = s.tweetRoles(ctx, id); err != nil {
		return OpenedTweet{}, err
	}
	if tweet.InReplyToID != "" {
		repliedTo, err := s.tweetByID(ctx, tweet.InReplyToID)
		switch {
		case errors.Is(err, ErrTweetNotFound):
			opened.RepliedTo = &LinkedTweet{ID: tweet.InReplyToID, TextWithExpandedLinks: "a post that is not in this archive"}
		case err != nil:
			return OpenedTweet{}, err
		default:
			linked := linkedArchivedTweet(repliedTo)
			opened.RepliedTo = &linked
		}
	}
	if opened.Quoted, err = s.quotedTweetOf(ctx, tweet); err != nil {
		return OpenedTweet{}, err
	}
	opened.Replies, opened.ReplyCountNotShown, err = s.replies(ctx, id)
	return opened, err
}

func (s *Store) tweetRoles(ctx context.Context, id string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `select role from tweet_roles where tweet_id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var roles []string
	for rows.Next() {
		var role string
		if err := rows.Scan(&role); err != nil {
			return nil, err
		}
		roles = append(roles, role)
	}
	return roles, rows.Err()
}

func (s *Store) replies(ctx context.Context, id string) ([]LinkedTweet, int, error) {
	var replyCount int
	if err := s.db.QueryRowContext(ctx, `select count(*) from tweets where in_reply_to_id = ?`, id).Scan(&replyCount); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `select `+tweetSelectColumns("t")+` from tweets t
where t.in_reply_to_id = ?
order by t.created_at asc, t.id asc
limit ?`, id, openedTweetReplyLimit)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var replies []LinkedTweet
	for rows.Next() {
		reply, err := scanTweet(rows)
		if err != nil {
			return nil, 0, err
		}
		replies = append(replies, linkedArchivedTweet(reply))
	}
	return replies, replyCount - len(replies), rows.Err()
}
