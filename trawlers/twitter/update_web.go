package twitter

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	updatecontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/twitter/internal/store"
	"github.com/opentrawl/opentrawl/twitter/internal/xweb"
	"google.golang.org/protobuf/proto"
)

const (
	webSessionMinSyncInterval           = 15 * time.Minute
	webSessionPageSize                  = 20
	webSessionPagesPerTimelineUpdate    = 5
	webSessionPagesPerDirectMessageSync = 3
	webSessionPagesPerFullUpdate        = 50
	webSessionPostLookupsPerUpdate      = 2
	// X puts a post someone bookmarks or likes again back at the top, so one
	// archived post does not show that everything below it is archived too.
	consecutiveArchivedPostsThatEndTimelineWalk = 3
)

var (
	xwebOriginOverride string
	xwebHTTPClient     *http.Client
)

type updateFlags struct {
	force    bool
	full     bool
	maxPages int
}

type webUpdateRunner struct {
	r           *runtime
	st          *store.Store
	client      *xweb.Client
	cfg         birdConfig
	now         func() time.Time
	policy      xweb.RateLimitPolicy
	addedTweets int
	addedDMs    int
	rateLimited []string
}

func (r *runtime) runWebSessionUpdateReport(cfg birdConfig) (*updatecontract.TrawlerArchiveUpdateReport, error) {
	var report *updatecontract.TrawlerArchiveUpdateReport
	err := r.withStore(func(st *store.Store) error {
		nowFn := func() time.Time { return time.Now().UTC() }
		now := nowFn()

		// Circuit breaker: do not keep hammering X with an expired session.
		sessionState, err := st.UpdateState(r.ctx, "auth:session_valid")
		if err != nil {
			return err
		}
		if sessionState.Cursor == "false" {
			return render.AccountProviderNoLongerAcceptsConnection(twitterAccountProviderName, twitterDisplayName)
		}

		// Minimum sync interval cooldown so back-to-back or dual-scheduled
		// updates do not waste X web quota.
		if !r.c.updateOpts.force && !r.c.updateOpts.full {
			lastSync, err := st.UpdateState(r.ctx, "web_session_last_sync")
			if err != nil {
				return err
			}
			if !lastSync.LastUpdateAt.IsZero() && now.Sub(lastSync.LastUpdateAt) < webSessionMinSyncInterval {
				if r.log != nil {
					_ = r.log.Info("web_session_cooldown_skip", fmt.Sprintf("last_sync=%s cooldown=%s", lastSync.LastUpdateAt.UTC().Format(time.RFC3339), webSessionMinSyncInterval))
				}
				report = &updatecontract.TrawlerArchiveUpdateReport{
					ArchiveRecordCountAddedByThisUpdate: proto.Uint64(0),
				}
				return nil
			}
		}

		policy := xweb.DefaultRateLimitPolicy()
		client, err := xweb.NewClient(xweb.ClientOptions{
			Origin:      xwebOriginOverride,
			HTTPClient:  r.httpClient(xwebHTTPClient),
			SessionPath: cfg.SessionPath(),
			Policy:      policy,
			Now:         nowFn,
			OnRateLimit: func(obs xweb.RateLimitObservation) {
				r.recordObservedWebRateLimit(st, policy, obs)
			},
		})
		if err != nil {
			return r.webSessionError(err)
		}

		runner := &webUpdateRunner{
			r:      r,
			st:     st,
			client: client,
			cfg:    cfg,
			now:    nowFn,
			policy: policy,
		}
		if err := runner.run(); err != nil {
			var authErr *xweb.WebSessionAuthError
			if errors.As(err, &authErr) {
				_ = st.SetWebSessionValid(r.ctx, false, nowFn())
				return render.AccountProviderNoLongerAcceptsConnection(twitterAccountProviderName, twitterDisplayName)
			}
			return r.webSessionError(err)
		}
		totalAdded := uint64(max(runner.addedTweets+runner.addedDMs, 0))
		report = &updatecontract.TrawlerArchiveUpdateReport{
			ArchiveRecordCountAddedByThisUpdate: proto.Uint64(totalAdded),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if report == nil {
		report = &updatecontract.TrawlerArchiveUpdateReport{}
	}
	return report, nil
}

func (r *runtime) recordObservedWebRateLimit(st *store.Store, policy xweb.RateLimitPolicy, obs xweb.RateLimitObservation) {
	if r.log != nil {
		msg := fmt.Sprintf("endpoint=%s remaining=%d limit=%d rate_limited=%t", obs.Endpoint, obs.Remaining, obs.Limit, obs.RateLimited)
		if !obs.ResetAt.IsZero() {
			msg += " reset_at=" + obs.ResetAt.UTC().Format(time.RFC3339)
		}
		_ = r.log.Info("xweb_rate_limit", msg)
	}
	shouldPersistReset := obs.RateLimited || (obs.HasQuota && obs.Remaining <= policy.RemainingSafetyFloor && !obs.ResetAt.IsZero())
	if shouldPersistReset {
		_ = st.RecordEndpointRateLimit(r.ctx, string(obs.Endpoint), obs.ResetAt, obs.Remaining, obs.Limit, obs.ObservedAt)
	}
}

func (s *webUpdateRunner) run() error {
	account, err := s.verifyAndBindAccount()
	if err != nil {
		return err
	}
	s.reportProgress("identity", 1, 1, "verified @"+account.Username)

	var steps []func() error
	for _, timeline := range s.accountTimelines(account) {
		steps = append(steps, func() error { return s.syncTimeline(timeline) })
	}
	steps = append(steps, s.lookUpPosts, func() error { return s.syncDirectMessages(account.UserID) })
	// X can refuse one kind of record for days, so the others still update.
	var stepFailures []error
	for _, step := range steps {
		err := step()
		var sessionRejected *xweb.WebSessionAuthError
		if errors.As(err, &sessionRejected) || s.r.ctx.Err() != nil {
			return err
		}
		stepFailures = append(stepFailures, err)
	}
	if err := errors.Join(stepFailures...); err != nil {
		return err
	}

	now := s.now()
	result := "ok"
	if len(s.rateLimited) > 0 {
		result = "partial: rate limited (" + strings.Join(s.rateLimited, ", ") + ")"
	}
	states := []store.UpdateStateUpdate{
		{Kind: "live_update", Cursor: "", LastResult: result, LastUpdateAt: now},
		{Kind: "auth:session_valid", Cursor: "true", LastResult: "true", LastUpdateAt: now},
	}
	if len(s.rateLimited) == 0 {
		states = append(states, store.UpdateStateUpdate{
			Kind:         "web_session_last_sync",
			Cursor:       formatUTCString(now),
			LastResult:   "ok",
			LastUpdateAt: now,
		})
	}
	if err := s.st.CommitLivePage(s.r.ctx, store.LivePage{
		UpdatedAt: now,
		States:    states,
	}); err != nil {
		return err
	}
	s.reportProgress("update", int64(s.addedTweets+s.addedDMs), 0, "X web update complete")
	return nil
}

func (s *webUpdateRunner) verifyAndBindAccount() (xweb.AuthenticatedWebAccount, error) {
	account, err := s.client.VerifyAccount(s.r.ctx)
	if err != nil {
		return xweb.AuthenticatedWebAccount{}, err
	}
	boundOwnerID, err := s.st.OwnerAuthorID(s.r.ctx)
	if err != nil {
		return xweb.AuthenticatedWebAccount{}, err
	}
	if boundOwnerID != "" && boundOwnerID != account.UserID {
		return xweb.AuthenticatedWebAccount{}, render.TrawlerArchiveBelongsToAnotherAccount(twitterDisplayName, twitterAccountProviderName)
	}
	if s.cfg.UserID != "" && s.cfg.UserID != account.UserID {
		return xweb.AuthenticatedWebAccount{}, render.TrawlerArchiveBelongsToAnotherAccount(twitterDisplayName, twitterAccountProviderName)
	}
	if err := s.cfg.SaveIdentity(account.UserID, account.Username); err != nil {
		return xweb.AuthenticatedWebAccount{}, err
	}
	return account, nil
}

func (s *webUpdateRunner) endpointInCooldown(endpoint xweb.WebEndpointName) (time.Time, bool, error) {
	resetAt, err := s.st.EndpointRateLimitResetAt(s.r.ctx, string(endpoint))
	if err != nil {
		return time.Time{}, false, err
	}
	if !resetAt.IsZero() && resetAt.After(s.now()) {
		return resetAt, true, nil
	}
	return time.Time{}, false, nil
}

// webAccountTimeline is one newest-first list of posts X keeps for the account.
type webAccountTimeline struct {
	endpoint  xweb.WebEndpointName
	phase     string
	role      string
	fetchPage func(cursor string) (xweb.WebTimelinePage, error)
	// newestPostFirst is false for bookmarks and likes, which X lists by when
	// they were saved.
	newestPostFirst  bool
	holdsOnlyReposts bool
}

func (s *webUpdateRunner) accountTimelines(account xweb.AuthenticatedWebAccount) []webAccountTimeline {
	searchTimeline := func(phase, role, searchQuery string, holdsOnlyReposts bool) webAccountTimeline {
		return webAccountTimeline{endpoint: xweb.WebEndpointSearch, phase: phase, role: role, newestPostFirst: true, holdsOnlyReposts: holdsOnlyReposts, fetchPage: func(cursor string) (xweb.WebTimelinePage, error) {
			return s.client.FetchSearchPage(s.r.ctx, searchQuery, webSessionPageSize, cursor)
		}}
	}
	return []webAccountTimeline{
		{endpoint: xweb.WebEndpointBookmarks, phase: "bookmarks", role: "bookmark", fetchPage: func(cursor string) (xweb.WebTimelinePage, error) {
			return s.client.FetchBookmarksPage(s.r.ctx, webSessionPageSize, cursor)
		}},
		// X's profile timeline leaves out replies, so these come from search. A
		// search for posts and reposts together sometimes returns the reposts
		// alone, which hides that posts are missing.
		searchTimeline("authored", "authored", "from:"+account.Username+" -filter:nativeretweets", false),
		searchTimeline("reposts", "authored", "from:"+account.Username+" filter:nativeretweets", true),
		searchTimeline("mentions", "mention", fmt.Sprintf("(@%s OR quoted_user_id:%s) -from:%s", account.Username, account.UserID, account.Username), false),
		{endpoint: xweb.WebEndpointLikes, phase: "likes", role: "like", fetchPage: func(cursor string) (xweb.WebTimelinePage, error) {
			return s.client.FetchLikesPage(s.r.ctx, account.UserID, webSessionPageSize, cursor)
		}},
	}
}

// syncTimeline archives the newest posts of a timeline and then goes on with
// the gaps earlier updates left, as far as this update's pages reach.
func (s *webUpdateRunner) syncTimeline(timeline webAccountTimeline) error {
	if resetAt, cooling, err := s.endpointInCooldown(timeline.endpoint); err != nil {
		return err
	} else if cooling {
		if s.r.log != nil {
			_ = s.r.log.Info("xweb_endpoint_cooldown_skip", fmt.Sprintf("endpoint=%s reset_at=%s", timeline.endpoint, resetAt.UTC().Format(time.RFC3339)))
		}
		s.rateLimited = append(s.rateLimited, timeline.phase)
		return nil
	}
	walk, err := s.st.TimelineWalk(s.r.ctx, timeline.phase)
	if err != nil {
		return err
	}
	consecutiveArchivedPosts, consecutivePostsWithoutGapBelow := 0, 0
	for range s.maxPagesFor(webSessionPagesPerTimelineUpdate) {
		page, err := timeline.fetchPage(walk.Cursor)
		var rateLimited *xweb.WebRateLimitedError
		if errors.As(err, &rateLimited) {
			s.rateLimited = append(s.rateLimited, timeline.phase)
			return nil
		}
		if err != nil {
			return fmt.Errorf("read X %s: %w", timeline.phase, err)
		}

		now := s.now()
		archivePage := store.LivePage{UpdatedAt: now}
		for _, profile := range page.Profiles {
			archivePage.Profiles = append(archivePage.Profiles, store.Profile{
				AuthorID:    profile.AuthorID,
				Handle:      profile.Handle,
				DisplayName: profile.DisplayName,
				LastSeenAt:  now,
			})
		}
		walkPage := store.TimelineWalkPage{NextCursor: page.NextCursor, HoldsPosts: len(page.Tweets) > 0}
		newPosts := 0
		for _, webTweet := range page.Tweets {
			archivedAt, archived, err := s.st.RoleFirstSeenAt(s.r.ctx, webTweet.ID, timeline.role)
			if err != nil {
				return err
			}
			archivePage.TimelineTweets = append(archivePage.TimelineTweets, storeTweetFromWeb(webTweet, now))
			if !archived {
				newPosts++
				archivePage.Roles = append(archivePage.Roles, store.Role{TweetID: webTweet.ID, Role: timeline.role, FirstSeenAt: now, LastSeenAt: now})
				consecutiveArchivedPosts, consecutivePostsWithoutGapBelow = 0, 0
				continue
			}
			consecutiveArchivedPosts++
			consecutivePostsWithoutGapBelow++
			if archivedAt.After(walk.NoGapBelowPostsArchivedBy) {
				consecutivePostsWithoutGapBelow = 0
			}
			postsThatEndWalk := min(consecutiveArchivedPostsThatEndTimelineWalk, len(page.Tweets))
			walkPage.ReachesArchivedPosts = walkPage.ReachesArchivedPosts || consecutiveArchivedPosts >= postsThatEndWalk
			walkPage.ReachesPostsWithoutGapBelow = walkPage.ReachesPostsWithoutGapBelow || consecutivePostsWithoutGapBelow >= postsThatEndWalk
		}
		if walkPage.HoldsPosts && timeline.newestPostFirst {
			walkPage.SkipsArchivedPosts, err = s.pageSkipsArchivedPosts(timeline, page, walk)
			if err != nil {
				return err
			}
		}
		if s.r.log != nil && (walkPage.SkipsArchivedPosts || !walkPage.HoldsPosts) {
			_ = s.r.log.Info("xweb_page_without_the_posts_that_come_next", "timeline="+timeline.phase)
		}
		readsOn := walkPage.HoldsPosts && page.NextCursor != "" && page.NextCursor != walk.Cursor
		if s.r.c.updateOpts.full {
			// A full sweep reads its pages whatever they hold, and leaves the
			// gaps to the updates after it.
			walk.Cursor = page.NextCursor
		} else {
			readCursor := walk.Cursor
			readsOn = walk.MoveOn(walkPage)
			archivePage.States = walk.States(now)
			if walk.Cursor != readCursor && walk.Cursor != page.NextCursor {
				consecutiveArchivedPosts, consecutivePostsWithoutGapBelow = 0, 0
			}
		}
		if err := s.st.CommitLivePage(s.r.ctx, archivePage); err != nil {
			return err
		}
		s.addedTweets += newPosts
		s.reportProgress(timeline.phase, int64(newPosts), int64(len(page.Tweets)), fmt.Sprintf("%s stored %d new posts", timeline.phase, newPosts))

		if !readsOn {
			return nil
		}
		if page.RateLimit.HasQuota && page.RateLimit.Remaining <= s.policy.RemainingSafetyFloor && !page.RateLimit.ResetAt.IsZero() {
			s.rateLimited = append(s.rateLimited, timeline.phase)
			return nil
		}
	}
	return nil
}

// archivedPostsThatShowPageSkipsPosts is more than X removes in a row.
const archivedPostsThatShowPageSkipsPosts = 5

// pageSkipsArchivedPosts reports whether a page goes past the archived posts
// that come next in the timeline and holds none of them. X's search sometimes
// answers with a few posts from months ago.
func (s *webUpdateRunner) pageSkipsArchivedPosts(timeline webAccountTimeline, page xweb.WebTimelinePage, walk *store.TimelineWalk) (bool, error) {
	nextArchivedPostIDs, err := s.st.NewestPostIDsWithoutGapBelow(s.r.ctx, walk, timeline.role, timeline.holdsOnlyReposts, walk.Cursor)
	if err != nil {
		return false, err
	}
	passedArchivedPosts := 0
	for _, archivedPostID := range nextArchivedPostIDs {
		if postIDIsOlder(archivedPostID, page.NextCursor) {
			break
		}
		if slices.ContainsFunc(page.Tweets, func(tweet xweb.WebTweet) bool { return tweet.ID == archivedPostID }) {
			return false, nil
		}
		passedArchivedPosts++
	}
	return passedArchivedPosts >= archivedPostsThatShowPageSkipsPosts, nil
}

// postIDIsOlder relies on X giving later posts higher numbers.
func postIDIsOlder(left, right string) bool {
	if len(left) != len(right) {
		return len(left) < len(right)
	}
	return left < right
}

// lookUpPosts reads posts one by one for what timelines leave out or let go
// stale: X Article bodies and the counts of posts no longer near the top.
func (s *webUpdateRunner) lookUpPosts() error {
	if _, cooling, err := s.endpointInCooldown(xweb.WebEndpointPosts); err != nil {
		return err
	} else if cooling {
		s.rateLimited = append(s.rateLimited, "posts")
		return nil
	}
	for range webSessionPostLookupsPerUpdate {
		now := s.now()
		postIDs, err := s.st.PostsToLookUpOnX(s.r.ctx, now, xweb.MaximumPostsPerLookup)
		if err != nil || len(postIDs) == 0 {
			return err
		}
		page, xAnsweredForEveryPost, err := s.client.FetchPostsByID(s.r.ctx, postIDs)
		var rateLimited *xweb.WebRateLimitedError
		if errors.As(err, &rateLimited) {
			s.rateLimited = append(s.rateLimited, "posts")
			return nil
		}
		if err != nil {
			return fmt.Errorf("look up X posts: %w", err)
		}
		archivePage := store.LivePage{UpdatedAt: now}
		returnedPostIDs := make(map[string]struct{}, len(page.Tweets))
		for _, webTweet := range page.Tweets {
			returnedPostIDs[webTweet.ID] = struct{}{}
			archivePage.Tweets = append(archivePage.Tweets, storeTweetFromWeb(webTweet, now))
		}
		for _, postID := range postIDs {
			if _, returned := returnedPostIDs[postID]; returned || xAnsweredForEveryPost {
				archivePage.TweetLookups = append(archivePage.TweetLookups, store.TweetLookup{TweetID: postID, ShownByX: returned})
			}
		}
		if err := s.st.CommitLivePage(s.r.ctx, archivePage); err != nil {
			return err
		}
		s.reportProgress("posts", int64(len(page.Tweets)), int64(len(postIDs)), fmt.Sprintf("looked up %d posts; X showed %d", len(postIDs), len(page.Tweets)))
	}
	return nil
}

func (s *webUpdateRunner) syncDirectMessages(ownerUserID string) error {
	if resetAt, cooling, err := s.endpointInCooldown(xweb.WebEndpointDMs); err != nil {
		return err
	} else if cooling {
		if s.r.log != nil {
			_ = s.r.log.Info("xweb_endpoint_cooldown_skip", fmt.Sprintf("endpoint=dms reset_at=%s", resetAt.UTC().Format(time.RFC3339)))
		}
		s.rateLimited = append(s.rateLimited, string(xweb.WebEndpointDMs))
		return nil
	}

	initial, err := s.client.FetchDirectMessageInboxInitialState(s.r.ctx, ownerUserID)
	if err != nil {
		var rlErr *xweb.WebRateLimitedError
		if errors.As(err, &rlErr) {
			s.rateLimited = append(s.rateLimited, string(xweb.WebEndpointDMs))
			return nil
		}
		return err
	}
	addedInitial, err := s.commitDMPage(initial)
	if err != nil {
		return err
	}
	s.addedDMs += addedInitial
	s.reportProgress("dms", int64(addedInitial), int64(len(initial.Messages)), fmt.Sprintf("dms stored %d new messages", addedInitial))

	if initial.RateLimit.HasQuota && initial.RateLimit.Remaining <= s.policy.RemainingSafetyFloor && !initial.RateLimit.ResetAt.IsZero() {
		s.rateLimited = append(s.rateLimited, string(xweb.WebEndpointDMs))
		return nil
	}

	// Only paginate older inbox_timeline pages when full backfill is requested
	// or every message on the initial inbox page was unseen.
	shouldPaginate := s.r.c.updateOpts.full || (len(initial.Messages) > 0 && addedInitial == len(initial.Messages))
	if !shouldPaginate {
		return nil
	}
	maxPages := s.maxPagesFor(webSessionPagesPerDirectMessageSync)
	for _, stream := range []struct {
		kind   string
		cursor string
	}{
		{kind: "trusted", cursor: initial.TrustedCursor},
		{kind: "untrusted", cursor: initial.UntrustedCursor},
	} {
		cursor := stream.cursor
		seenCursors := map[string]struct{}{}
		for pageNum := 0; cursor != "" && pageNum < maxPages; pageNum++ {
			if _, dup := seenCursors[cursor]; dup {
				break
			}
			seenCursors[cursor] = struct{}{}
			page, err := s.client.FetchDirectMessageInboxTimeline(s.r.ctx, ownerUserID, stream.kind, cursor)
			if err != nil {
				var rlErr *xweb.WebRateLimitedError
				if errors.As(err, &rlErr) {
					s.rateLimited = append(s.rateLimited, string(xweb.WebEndpointDMs))
					return nil
				}
				return err
			}
			added, err := s.commitDMPage(page)
			if err != nil {
				return err
			}
			s.addedDMs += added
			s.reportProgress("dms", int64(added), int64(len(page.Messages)), fmt.Sprintf("dms (%s) stored %d new messages", stream.kind, added))
			if page.RateLimit.HasQuota && page.RateLimit.Remaining <= s.policy.RemainingSafetyFloor && !page.RateLimit.ResetAt.IsZero() {
				s.rateLimited = append(s.rateLimited, string(xweb.WebEndpointDMs))
				return nil
			}
			if !s.r.c.updateOpts.full && added == 0 {
				break
			}
			next := page.TrustedCursor
			if stream.kind == "untrusted" {
				next = page.UntrustedCursor
			}
			cursor = next
		}
	}
	return nil
}

func (s *webUpdateRunner) commitDMPage(page xweb.WebDirectMessageInboxPage) (int, error) {
	now := s.now()
	profiles := make([]store.Profile, 0, len(page.Profiles))
	for _, p := range page.Profiles {
		profiles = append(profiles, store.Profile{
			AuthorID:    p.AuthorID,
			Handle:      p.Handle,
			DisplayName: p.DisplayName,
			LastSeenAt:  now,
		})
	}
	convs := make([]store.DirectMessageConversation, 0, len(page.Conversations))
	for _, c := range page.Conversations {
		convs = append(convs, store.DirectMessageConversation{
			ID:                   c.ID,
			InboxKind:            c.InboxKind,
			ConversationKind:     c.ConversationKind,
			Title:                c.Title,
			ParticipantAuthorID:  c.ParticipantAuthorID,
			ParticipantAuthorIDs: c.ParticipantAuthorIDs,
			UnreadCount:          c.UnreadCount,
			LastMessageAt:        c.LastMessageAt,
		})
	}
	msgs := make([]store.DirectMessage, 0, len(page.Messages))
	for _, m := range page.Messages {
		msgs = append(msgs, store.DirectMessage{
			ID:             m.ID,
			ConversationID: m.ConversationID,
			CreatedAt:      m.CreatedAt,
			SenderAuthorID: m.SenderAuthorID,
			Direction:      m.Direction,
			Text:           m.Text,
			MediaCount:     m.MediaCount,
			RawJSON:        m.RawJSON,
		})
	}
	return s.st.CommitDirectMessageBatch(s.r.ctx, store.DirectMessageBatch{
		Profiles:      profiles,
		Conversations: convs,
		Messages:      msgs,
		UpdatedAt:     now,
	})
}

func (s *webUpdateRunner) maxPagesFor(defaultIncremental int) int {
	if s.r.c.updateOpts.maxPages > 0 {
		return s.r.c.updateOpts.maxPages
	}
	if s.r.c.updateOpts.full {
		return webSessionPagesPerFullUpdate
	}
	return defaultIncremental
}

func (s *webUpdateRunner) reportProgress(phase string, done, total int64, message string) {
	if s.r.req == nil || s.r.req.ReportTrawlerCommandProgress == nil {
		return
	}
	s.r.req.ReportTrawlerCommandProgress(trawlkit.Progress{
		Phase:   phase,
		Done:    done,
		Total:   total,
		Message: message,
	})
}

func storeTweetFromWeb(wt xweb.WebTweet, now time.Time) store.Tweet {
	return store.Tweet{
		ID:               wt.ID,
		CreatedAt:        wt.CreatedAt,
		AuthorID:         wt.AuthorID,
		AuthorHandle:     wt.AuthorHandle,
		AuthorName:       wt.AuthorName,
		Text:             wt.Text,
		InReplyToID:      wt.InReplyToID,
		ConversationID:   wt.ConversationID,
		QuotedTweetID:    wt.QuotedTweetID,
		LikeCount:        wt.LikeCount,
		RetweetCount:     wt.RetweetCount,
		ReplyCount:       wt.ReplyCount,
		ViewCount:        wt.ViewCount,
		QuoteCount:       wt.QuoteCount,
		BookmarkCount:    wt.BookmarkCount,
		HasMedia:         wt.HasMedia,
		RawJSON:          wt.RawJSON,
		FirstSource:      "live",
		MetricsFetchedAt: now,
	}
}

func formatUTCString(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}
