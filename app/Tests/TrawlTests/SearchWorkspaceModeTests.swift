import Testing

@testable import Trawl
@testable import TrawlClient
@testable import TrawlCore

@Test func searchWorkspaceShowsOnlyItsFieldUntilThereIsAQueryOutcome() {
  #expect(SearchWorkspaceMode.resolve(phase: .idle, resultCount: 0) == .field)
  #expect(SearchWorkspaceMode.resolve(phase: .loading, resultCount: 0) == .outcome)
  #expect(SearchWorkspaceMode.resolve(phase: .complete, resultCount: 0) == .outcome)
  #expect(
    SearchWorkspaceMode.resolve(phase: .failed("Synthetic failure."), resultCount: 0) == .outcome)
}

@Test func searchWorkspaceKeepsUsefulPartialResultsInTheResultsLayout() {
  #expect(SearchWorkspaceMode.resolve(phase: .complete, resultCount: 1) == .results)
  #expect(SearchWorkspaceMode.resolve(phase: .partial, resultCount: 1) == .results)
  #expect(SearchWorkspaceMode.resolve(phase: .partial, resultCount: 0) == .outcome)
}

@Test func searchWorkspaceKeepsTheResultsLayoutWhileAReplacementSearchRuns() {
  #expect(SearchWorkspaceMode.resolve(phase: .loading, resultCount: 1) == .results)
  #expect(
    SearchWorkspaceMode.resolve(phase: .failed("Synthetic failure."), resultCount: 1) == .results)
}

@Test func retainedResultsStayVisibleForTimeoutAndFailure() {
  #expect(SearchWorkspaceMode.resolve(phase: .timedOut, resultCount: 1) == .results)
  #expect(
    SearchWorkspaceMode.resolve(phase: .failed("Synthetic failure."), resultCount: 1) == .results)
}

@Test func retainedResultCopyNamesTheCommittedQueryAndFailure() {
  #expect(
    OperationalCopy.Search.retainedResults(for: .loading, query: "old")
      == "Showing results for old while searching.")
  #expect(
    OperationalCopy.Search.retainedResults(for: .timedOut, query: "old")
      == "Showing results for old. The new search timed out. Try again.")
  #expect(
    OperationalCopy.Search.retainedResults(for: .failed("bad"), query: "old")
      == "Showing results for old. The new search failed. Try again.")
}
