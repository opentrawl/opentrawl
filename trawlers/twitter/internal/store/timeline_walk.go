package store

import (
	"context"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	unfinishedTimelineWalkStatePrefix = "timeline_unfinished_walk:"
	finishedTimelineWalkStatePrefix   = "timeline_finished_walk:"
)

// TimelineWalk is the way updates take through one X timeline, from its newest
// post down to posts that have all older ones archived. It can take several
// updates. Each starts at the newest post, so a walk can leave more than one
// gap, and every gap keeps its cursor until an update has filled it.
type TimelineWalk struct {
	timelineName string
	// NoGapBelowPostsArchivedBy is the time of the last finished walk or the
	// archive import. Every post archived by then has all older ones archived.
	// It is zero until there has been one.
	NoGapBelowPostsArchivedBy time.Time
	// Cursor is the page to read next, or empty for the newest posts.
	Cursor string
	// cursorIsFromEarlierUpdate says that an earlier update stopped at Cursor.
	cursorIsFromEarlierUpdate bool
	// lowerGapCursors are where the gaps below Cursor begin, newest first.
	lowerGapCursors []string
	finished        bool
}

// TimelineWalkPage is what the page at Cursor says about the way on.
type TimelineWalkPage struct {
	NextCursor string
	HoldsPosts bool
	// ReachesArchivedPosts says that the page meets posts any update archived.
	ReachesArchivedPosts bool
	// ReachesPostsWithoutGapBelow says that it meets posts archived by
	// NoGapBelowPostsArchivedBy.
	ReachesPostsWithoutGapBelow bool
	// SkipsArchivedPosts says that X left out posts the page should hold.
	SkipsArchivedPosts bool
}

// MoveOn takes the walk past the page at Cursor and reports whether this
// update should read on. When it should not and the walk is not finished, the
// next update reads the same page again.
func (w *TimelineWalk) MoveOn(page TimelineWalkPage) bool {
	hasLowerGap := len(w.lowerGapCursors) > 0
	timelineCanEndHere := !hasLowerGap && w.NoGapBelowPostsArchivedBy.IsZero()
	hasNextPage := page.NextCursor != "" && page.NextCursor != w.Cursor
	switch {
	case page.SkipsArchivedPosts:
		return false
	case !page.HoldsPosts:
		// X sometimes sends an empty page in the middle of a timeline, so it
		// takes a second one, in a later update, to end the walk.
		w.finished = timelineCanEndHere && w.cursorIsFromEarlierUpdate
		return false
	case hasLowerGap && (page.ReachesArchivedPosts || page.NextCursor == w.lowerGapCursors[0]):
		w.Cursor, w.lowerGapCursors = w.lowerGapCursors[0], w.lowerGapCursors[1:]
		w.cursorIsFromEarlierUpdate = true
		return true
	case !hasLowerGap && page.ReachesPostsWithoutGapBelow:
		w.finished = true
		return false
	case !hasNextPage:
		w.finished = timelineCanEndHere
		return false
	default:
		w.Cursor, w.cursorIsFromEarlierUpdate = page.NextCursor, false
		return true
	}
}

// States are what the next update needs to go on with the walk.
func (w *TimelineWalk) States(at time.Time) []UpdateStateUpdate {
	if w.finished {
		return []UpdateStateUpdate{
			{Kind: unfinishedTimelineWalkStatePrefix + w.timelineName, LastResult: "ok", LastUpdateAt: at},
			{Kind: finishedTimelineWalkStatePrefix + w.timelineName, LastResult: "ok", LastUpdateAt: at},
		}
	}
	gapCursors := strings.Fields(strings.Join(append([]string{w.Cursor}, w.lowerGapCursors...), "\n"))
	return []UpdateStateUpdate{{
		Kind:         unfinishedTimelineWalkStatePrefix + w.timelineName,
		Cursor:       strings.Join(gapCursors, "\n"),
		LastResult:   "unfinished",
		LastUpdateAt: at,
	}}
}

func (s *Store) TimelineWalk(ctx context.Context, timelineName string) (*TimelineWalk, error) {
	unfinishedWalk, err := s.UpdateState(ctx, unfinishedTimelineWalkStatePrefix+timelineName)
	if err != nil {
		return nil, err
	}
	lastTimeWithoutGap, err := s.UpdateState(ctx, finishedTimelineWalkStatePrefix+timelineName)
	if err == nil && lastTimeWithoutGap.LastUpdateAt.IsZero() {
		lastTimeWithoutGap, err = s.UpdateState(ctx, "archive_import")
	}
	return newTimelineWalk(timelineName, unfinishedWalk.Cursor, lastTimeWithoutGap.LastUpdateAt), err
}

func newTimelineWalk(timelineName, savedGapCursors string, noGapBelowPostsArchivedBy time.Time) *TimelineWalk {
	return &TimelineWalk{
		timelineName:              timelineName,
		NoGapBelowPostsArchivedBy: noGapBelowPostsArchivedBy,
		lowerGapCursors:           strings.Fields(savedGapCursors),
	}
}

// NewestPostIDsWithoutGapBelow returns the 50 newest archived posts at which a
// walk may end. None is newer than highestPostID, unless that is empty.
func (s *Store) NewestPostIDsWithoutGapBelow(ctx context.Context, walk *TimelineWalk, role string, onlyReposts bool, highestPostID string) ([]string, error) {
	highest := int64(math.MaxInt64)
	if highestPostID != "" {
		var err error
		if highest, err = strconv.ParseInt(highestPostID, 10, 64); err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `select r.tweet_id from tweet_roles r
join tweets t on t.id = r.tweet_id
where r.role = ? and r.first_seen_at <= ? and cast(r.tweet_id as integer) <= ? and (t.text like 'RT @%') = ?
order by cast(r.tweet_id as integer) desc limit 50`, role, formatUTC(walk.NoGapBelowPostsArchivedBy), highest, onlyReposts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
