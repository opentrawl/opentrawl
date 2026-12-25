package twitter

import (
	ckflags "github.com/opentrawl/opentrawl/trawlkit/flags"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/twitter/internal/store"
)

func (r *runtime) runStats() (*command.TrawlerCommandResponse, error) {
	// The one --limit contract (trawlkit/flags): --limit N is honored exactly,
	// a limit below 1 is a usage error, no hidden cap. stats is a bounded
	// top-N ranking.
	limitN, err := ckflags.Limit(r.c.statsLimit, r.c.statsLimitSet)
	if err != nil {
		return nil, usageErr(err)
	}
	parsedWindow, err := parseStatsWindow(r.c.statsWindow)
	if err != nil {
		return nil, usageErr(render.OptionValueIsNotValid("window"))
	}
	statsMetric, err := store.ParseTweetStatsRankingMetric(r.c.statsBy)
	if err != nil {
		return nil, usageErr(render.OptionValueMustBeOneOf("by", store.TweetStatsRankingMetricNames()))
	}
	filter := store.StatsFilter{Window: parsedWindow, Metric: statsMetric, Limit: limitN}
	var response *command.TrawlerCommandResponse
	err = r.withReadOnlyStore(func(st *store.Store) error {
		result, err := st.Stats(r.ctx, filter)
		if err != nil {
			return err
		}
		response = twitterStatsCommandResponse(newStatsEnvelope(result, statsMetric))
		return nil
	})
	return response, err
}

func newStatsEnvelope(result store.StatsResult, rankingMetric store.TweetStatsRankingMetric) statsEnvelope {
	comparisonMetric := store.TweetViewsRankingMetric
	if rankingMetric.Name == comparisonMetric.Name {
		comparisonMetric = store.TweetLikesRankingMetric
	}
	rows := make([]statsRow, 0, len(result.Tweets))
	for _, tweet := range result.Tweets {
		row := statsRow{
			Ref:       store.TweetRef(tweet.ID),
			Text:      store.TweetTextWithExpandedLinks(tweet),
			timeValue: tweet.CreatedAt,
		}
		if !tweet.MetricsFetchedAt.IsZero() {
			rankingCount, comparisonCount := rankingMetric.CountOf(tweet), comparisonMetric.CountOf(tweet)
			row.rankingCount, row.comparisonCount = &rankingCount, &comparisonCount
		}
		rows = append(rows, row)
	}
	return statsEnvelope{
		RankingMetricName:    rankingMetric.Name,
		ComparisonMetricName: comparisonMetric.Name,
		Population:           result.Population,
		PostsWithoutCounts:   result.CountsMissing,
		Results:              rows,
	}
}
