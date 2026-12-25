package federation

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
)

type searchRunResult struct {
	searchMatchesFromTrawler *federation.TrawlerSearchResult
	failure                  *federation.TrawlerOperationFailure
}

func Search(
	ctx context.Context,
	trawlers []SearchTrawler,
	query trawlkit.Query,
	resultLimit uint32,
) *federation.FederatedTrawlerSearchOperation {
	response := &federation.FederatedTrawlerSearchOperation{ResultLimit: resultLimit}
	query.Limit = int(resultLimit)
	searchRunResults := make([]searchRunResult, len(trawlers))
	var waitForTrawlers sync.WaitGroup
	for trawlerIndex := range trawlers {
		waitForTrawlers.Add(1)
		go func(trawlerIndex int) {
			defer waitForTrawlers.Done()
			searchRunResults[trawlerIndex] = runSearchTrawler(ctx, trawlers[trawlerIndex], query)
		}(trawlerIndex)
	}
	waitForTrawlers.Wait()

	mergedSearchMatches := make([]*federation.FederatedSearchMatch, 0)
	successfulTrawlerCount := 0
	for _, searchRunResult := range searchRunResults {
		if searchRunResult.failure != nil {
			response.OperationFailures = append(response.OperationFailures, searchRunResult.failure)
			continue
		}
		trawlerSearchMatches := searchRunResult.searchMatchesFromTrawler
		response.TrawlerSearchResults = append(response.TrawlerSearchResults, trawlerSearchMatches)
		if trawlerSearchMatches.GetMoreSearchMatchesExist() ||
			trawlerSearchMatches.GetTotalSearchMatches() >
				uint64(len(trawlerSearchMatches.GetSearchMatchesFromTrawlerInDisplayOrder())) {
			response.MoreSearchMatchesExist = true
		}
		mergedSearchMatches = append(mergedSearchMatches, trawlerSearchMatches.GetSearchMatchesFromTrawlerInDisplayOrder()...)
		successfulTrawlerCount++
	}
	sortCrossTrawlerSearchMatchesByNewestAssociatedTime(mergedSearchMatches, time.Now())
	if uint64(len(mergedSearchMatches)) > uint64(resultLimit) {
		mergedSearchMatches = mergedSearchMatches[:int(resultLimit)]
		response.MoreSearchMatchesExist = true
	}
	response.SearchMatchesInDisplayOrder = mergedSearchMatches
	response.Outcome = OutcomeForCounts(successfulTrawlerCount, len(response.OperationFailures))
	return response
}

func runSearchTrawler(ctx context.Context, trawler SearchTrawler, query trawlkit.Query) (searchRun searchRunResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			searchRun = searchRunResult{failure: panicFailure(trawler.Manifest, recovered)}
		}
	}()
	trawlerSearchResponse, localShortReferencesByCanonicalRecordReference, failure := trawler.Run(ctx, query)
	if failure != nil {
		searchRun.failure = callbackFailure(ctx, trawler.Manifest, failure)
		return searchRun
	}
	if ctx.Err() != nil {
		searchRun.failure = callbackFailure(ctx, trawler.Manifest, &federation.TrawlerOperationFailure{
			FailureMessage: ctx.Err().Error(),
		})
		return searchRun
	}
	projectedSearchMatches, err := convertTrawlerSearchResponseToFederationTrawlerSearchResult(
		trawler.Manifest,
		trawlerSearchResponse,
		localShortReferencesByCanonicalRecordReference,
	)
	if err != nil {
		searchRun.failure = operationFailure(trawler.Manifest, err.Error(), federation.FailureCode_FAILURE_CODE_INTERNAL)
		return searchRun
	}
	if resolvedPersonFilter := query.PersonFilter.ResolvedPersonFilter(); resolvedPersonFilter != nil {
		projectedSearchMatches.SearchPersonFilterResolution = &federation.SearchPersonFilterResolution{
			PersonFilterText: resolvedPersonFilter.PersonFilterText,
			ResolvedExactPersonFilterIdentifiers: append(
				[]*person.ExactPersonFilterIdentifier(nil),
				resolvedPersonFilter.ExactPersonFilterIdentifiers...,
			),
		}
	}
	searchRun.searchMatchesFromTrawler = projectedSearchMatches
	return searchRun
}

func convertTrawlerSearchResponseToFederationTrawlerSearchResult(
	manifest *federation.RegisteredTrawlerManifest,
	trawlerSearchResponse *search.TrawlerSearchResponse,
	localShortReferencesByCanonicalRecordReference []trawlkit.CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference,
) (*federation.TrawlerSearchResult, error) {
	registeredTrawlerIdentity := manifest.GetRegisteredTrawler()
	if trawlkit.RegisteredTrawlerIdentityText(registeredTrawlerIdentity) == "" {
		return nil, fmt.Errorf("manifest trawler identity is empty")
	}
	if trawlerSearchResponse == nil {
		return nil, fmt.Errorf("trawler search response is missing")
	}
	projectedSearchMatches := &federation.TrawlerSearchResult{
		RegisteredTrawler:              registeredTrawlerIdentity,
		RegisteredTrawlerDisplayName:   trawlerDisplayName(manifest),
		TotalSearchMatches:             trawlerSearchResponse.GetTotalSearchMatches(),
		MoreSearchMatchesExist:         trawlerSearchResponse.GetMoreSearchMatchesExist(),
		TotalSearchMatchesIsLowerBound: trawlerSearchResponse.GetTotalSearchMatchesIsLowerBound(),
		EmptySearchNextCommands:        trawlerSearchResponse.GetEmptySearchNextCommands(),
	}
	for searchMatchIndex, trawlerFederatedSearchMatch := range trawlerSearchResponse.GetTrawlerSearchMatchesInDisplayOrder() {
		if trawlerFederatedSearchMatch == nil || trawlerFederatedSearchMatch.GetSearchMatchPresentation() == nil {
			return nil, fmt.Errorf("search match %d has no presentation", searchMatchIndex)
		}
		localShortReference := trawlkit.LocalTrawlerShortReferenceForCanonicalArchiveRecordReference(
			localShortReferencesByCanonicalRecordReference,
			trawlerFederatedSearchMatch.GetCanonicalRecordReference(),
		)
		globallyRoutableTrawlLink, err := trawlkit.ComposeGloballyRoutableTrawlLink(trawlkit.GloballyRoutableTrawlLinkRoute{
			RegisteredTrawler:   registeredTrawlerIdentity,
			LocalShortReference: localShortReference,
		})
		if err != nil {
			return nil, fmt.Errorf("search match %d globally routable trawl link: %w", searchMatchIndex, err)
		}
		projectedSearchMatches.SearchMatchesFromTrawlerInDisplayOrder = append(projectedSearchMatches.SearchMatchesFromTrawlerInDisplayOrder, &federation.FederatedSearchMatch{
			RecordAnchor:            trawlerFederatedSearchMatch.GetRecordAnchor(),
			SearchMatchPresentation: trawlerFederatedSearchMatch.GetSearchMatchPresentation(),
			TrawlLink:               globallyRoutableTrawlLink,
		})
	}
	return projectedSearchMatches, nil
}

func sortCrossTrawlerSearchMatchesByNewestAssociatedTime(
	searchMatches []*federation.FederatedSearchMatch,
	referenceTime time.Time,
) {
	sort.SliceStable(searchMatches, func(leftIndex, rightIndex int) bool {
		leftTime, leftHasAssociatedTime := searchResultAssociatedTimeForCrossTrawlerMerge(searchMatches[leftIndex].GetSearchMatchPresentation())
		rightTime, rightHasAssociatedTime := searchResultAssociatedTimeForCrossTrawlerMerge(searchMatches[rightIndex].GetSearchMatchPresentation())
		if leftHasAssociatedTime != rightHasAssociatedTime {
			return leftHasAssociatedTime
		}
		if leftHasAssociatedTime && !leftTime.Equal(rightTime) {
			leftIsFuture := leftTime.After(referenceTime)
			rightIsFuture := rightTime.After(referenceTime)
			if leftIsFuture != rightIsFuture {
				return !leftIsFuture
			}
			if leftIsFuture {
				return leftTime.Before(rightTime)
			}
			return leftTime.After(rightTime)
		}
		return false
	})
}

func searchResultAssociatedTimeForCrossTrawlerMerge(presentation *search.SearchMatchPresentation) (time.Time, bool) {
	if presentation == nil {
		return time.Time{}, false
	}
	associatedTime := presentation.GetMatchingRecordAssociatedTime()
	if calendarDate := associatedTime.GetCalendarDate(); calendarDate != nil {
		return time.Date(
			int(calendarDate.GetCalendarYear()), time.Month(calendarDate.GetCalendarMonthNumber()),
			int(calendarDate.GetCalendarDayOfMonth()), 0, 0, 0, 0,
			time.FixedZone("", int(associatedTime.GetEventUtcOffsetSecondsRecordedBySourceArchive())),
		), true
	}
	exactAssociatedTime := associatedTime.GetExactTime()
	if exactAssociatedTime == nil || !exactAssociatedTime.IsValid() {
		return time.Time{}, false
	}
	return exactAssociatedTime.AsTime(), true
}
