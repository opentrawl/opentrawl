package store

import (
	"testing"
	"time"
)

var (
	lastFinishedWalk = time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	morePosts        = func(nextCursor string) TimelineWalkPage {
		return TimelineWalkPage{NextCursor: nextCursor, HoldsPosts: true}
	}
	archivedPosts       = TimelineWalkPage{NextCursor: "beyond", HoldsPosts: true, ReachesArchivedPosts: true}
	postsWithoutGap     = TimelineWalkPage{NextCursor: "beyond", HoldsPosts: true, ReachesArchivedPosts: true, ReachesPostsWithoutGapBelow: true}
	emptyPage           = TimelineWalkPage{}
	pageWithPostsMissed = TimelineWalkPage{NextCursor: "beyond", HoldsPosts: true, ReachesArchivedPosts: true, ReachesPostsWithoutGapBelow: true, SkipsArchivedPosts: true}
)

// nextUpdate reads pages the way one update does and starts the walk again
// from what it saved.
func nextUpdate(t *testing.T, walk *TimelineWalk, pages ...TimelineWalkPage) *TimelineWalk {
	t.Helper()
	for index, page := range pages {
		if readsOn := walk.MoveOn(page); !readsOn && index < len(pages)-1 {
			t.Fatalf("update stopped at page %d of %d", index+1, len(pages))
		}
	}
	return newTimelineWalk("authored", walk.States(lastFinishedWalk.Add(time.Hour))[0].Cursor, walk.NoGapBelowPostsArchivedBy)
}

func assertGaps(t *testing.T, walk *TimelineWalk, wanted ...string) {
	t.Helper()
	if len(walk.lowerGapCursors) != len(wanted) {
		t.Fatalf("gaps = %q, want %q", walk.lowerGapCursors, wanted)
	}
	for index := range wanted {
		if walk.lowerGapCursors[index] != wanted[index] {
			t.Fatalf("gaps = %q, want %q", walk.lowerGapCursors, wanted)
		}
	}
}

func TestUpdateThatStopsEarlyKeepsTheGapAnEarlierUpdateLeft(t *testing.T) {
	walk := newTimelineWalk("authored", "", lastFinishedWalk)
	walk = nextUpdate(t, walk, morePosts("a"), morePosts("b"))
	assertGaps(t, walk, "b")
	walk = nextUpdate(t, walk, morePosts("c"))
	assertGaps(t, walk, "c", "b")
}

func TestUpdateFillsEveryGapAfterABurstOfNewPosts(t *testing.T) {
	walk := newTimelineWalk("authored", "b", lastFinishedWalk)
	walk = nextUpdate(t, walk, morePosts("c"), morePosts("d"))
	assertGaps(t, walk, "d", "b")
	if walk.MoveOn(archivedPosts); walk.Cursor != "d" {
		t.Fatalf("after the newest posts the walk went to %q, want d", walk.Cursor)
	}
	if walk.MoveOn(archivedPosts); walk.Cursor != "b" {
		t.Fatalf("after the first gap the walk went to %q, want b", walk.Cursor)
	}
	if walk.MoveOn(postsWithoutGap) || !walk.finished {
		t.Fatal("walk did not finish below the last gap")
	}
}

func TestJumpToAGapNeverFinishesTheWalk(t *testing.T) {
	walk := newTimelineWalk("likes", "b", lastFinishedWalk)
	if !walk.MoveOn(postsWithoutGap) || walk.finished || walk.Cursor != "b" {
		t.Fatalf("walk went to %q, finished = %t; want it to read on at b", walk.Cursor, walk.finished)
	}
}

func TestPageXLeftPostsOutOfIsReadAgain(t *testing.T) {
	for name, badPage := range map[string]TimelineWalkPage{"empty": emptyPage, "posts missing": pageWithPostsMissed} {
		t.Run(name, func(t *testing.T) {
			walk := newTimelineWalk("likes", "", lastFinishedWalk)
			walk = nextUpdate(t, walk, morePosts("a"), badPage)
			assertGaps(t, walk, "a")
			walk = nextUpdate(t, walk, archivedPosts, badPage)
			assertGaps(t, walk, "a")
		})
	}
}

func TestFirstWalkEndsWhereTheTimelineStaysEmpty(t *testing.T) {
	walk := newTimelineWalk("likes", "", time.Time{})
	walk = nextUpdate(t, walk, morePosts("a"), emptyPage)
	assertGaps(t, walk, "a")
	walk.MoveOn(archivedPosts)
	if walk.MoveOn(emptyPage) || !walk.finished {
		t.Fatal("walk did not finish at the end of the timeline")
	}
}
