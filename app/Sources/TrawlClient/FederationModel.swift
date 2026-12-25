import Foundation

public enum OperationOutcome: Sendable, Equatable {
  case complete
  case partial
  case failed
}

public enum TrawlerFailureCode: Sendable, Equatable {
  case unavailable
  case permission
  case authentication
  case invalidInput
  case notFound
  case timeout
  case internalError
  case cancelled
  case alreadyUpdating
  /// The failure message is a sentence the output library wrote.
  case libraryWordedOperationFailure
}

public struct TrawlerOperationFailure: Sendable, Equatable, Identifiable {
  public let failedTrawler: RegisteredTrawlerIdentity
  public let registeredTrawlerDisplayName: String
  public let failureCode: TrawlerFailureCode
  public let failureMessage: String

  public var id: String {
    "\(failedTrawler.registeredTrawlerIdentity):\(failureCode):\(failureMessage)"
  }
}

public struct TrawlerSkippedFromOperation: Sendable, Equatable, Identifiable {
  public let skippedTrawler: RegisteredTrawlerIdentity
  public let registeredTrawlerDisplayName: String
  public let skipReason: String

  public var id: RegisteredTrawlerIdentity { skippedTrawler }
}

public struct TrawlerBranding: Sendable, Equatable {
  public let symbolName: String
  public let accentColor: String
  public let iconNameInMacAppAssetCatalog: String
  public let bundleIdentifier: String
  public let artworkBundleIdentifier: String
}

public struct TrawlerPrivacyBoundary: Sendable, Equatable {
  public let archiveContentReadByTrawler: String
  public let archiveContentThatLeavesMachine: String
  public let networkRequestsMadeByTrawler: String
}

public enum SharedTrawlerOperation: String, Sendable, Equatable {
  case metadata
  case status
  case update
  case search
  case open
  case who
  case conversations
  case messages
}

public enum RegisteredTrawlerCommand: Sendable, Equatable {
  case sharedTrawlerOperation(SharedTrawlerOperation)
  case bespokeTrawlerCommandName(String)
}

public enum RegisteredTrawlerCommandDiscoveryPlacement: Sendable, Equatable {
  case shownInBareTrawlOverviewAndTrawlerNamespaceHelp
  case shownOnlyInTrawlerNamespaceHelp
  case routedOnlyByRootSharedCommand
}

public struct RegisteredTrawlerCommandFlagDeclaration: Sendable, Equatable {
  public let trawlerCommandFlagName: String
  public let trawlerCommandFlagHelpDescription: String
  public let trawlerCommandFlagDefaultValue: String
}

public struct RegisteredTrawlerCommandDeclaration: Sendable, Equatable {
  public let registeredTrawlerCommand: RegisteredTrawlerCommand
  public let trawlerCommandHelpDescription: String
  public let trawlerCommandPositionalArgumentNames: [String]
  public let trawlerCommandFlagDeclarations: [RegisteredTrawlerCommandFlagDeclaration]
  public let trawlerCommandDiscoveryPlacement: RegisteredTrawlerCommandDiscoveryPlacement
}

public enum SourceFreshnessDependency: Sendable, Equatable {
  case none
  case sourceAppRunning
}

public struct RegisteredTrawlerManifest: Sendable, Equatable {
  public let registeredTrawler: RegisteredTrawlerIdentity
  public let registeredTrawlerCommandName: String
  public let registeredTrawlerDisplayName: String
  public let trawlerBranding: TrawlerBranding?
  public let registeredTrawlerAliases: [String]
  public let registeredTrawlerPrivacyBoundary: TrawlerPrivacyBoundary
  public let registeredTrawlerCommandDeclarations: [RegisteredTrawlerCommandDeclaration]
  public let sourceFreshnessDependency: SourceFreshnessDependency
}

public enum RegisteredTrawlerReleaseState: Sendable, Equatable {
  case available
  case comingSoon
}

public struct RegisteredTrawlerCatalogEntry: Sendable, Equatable, Identifiable {
  public let registeredTrawlerManifest: RegisteredTrawlerManifest
  public let registeredTrawlerReleaseState: RegisteredTrawlerReleaseState
  public let registeredTrawlerIsEnabled: Bool

  public var id: RegisteredTrawlerIdentity {
    registeredTrawlerManifest.registeredTrawler
  }
}

public struct ArchiveContentCountAfterLastSuccessfullyCompletedUpdate:
  Sendable, Equatable, Identifiable
{
  public let archiveContentKindName: String
  public let archiveContentKindDisplayName: String
  public let archiveContentCount: UInt64

  public var id: String { archiveContentKindName }
}

public enum SourceAppSyncLiveness: Sendable, Equatable {
  case notApplicable
  case sourceAppRunning
  case sourceAppNotRunning
}

public enum ArchiveLiveSyncCredentialStatus: Sendable, Equatable {
  case notApplicable
  case available
  case requiresSignedApp
  case notConnected
}

public struct ArchiveWeeklyRecordCount: Sendable, Equatable, Identifiable {
  public let utcWeekStartUnixSeconds: Int64
  public let recordCount: UInt64

  public var id: Int64 {
    utcWeekStartUnixSeconds
  }

  public var utcWeekStartTime: Date {
    Date(timeIntervalSince1970: TimeInterval(utcWeekStartUnixSeconds))
  }

  public init(utcWeekStartUnixSeconds: Int64, recordCount: UInt64) {
    self.utcWeekStartUnixSeconds = utcWeekStartUnixSeconds
    self.recordCount = recordCount
  }
}

public struct ArchiveWeeklyHistory: Sendable, Equatable {
  public let oldestArchivedRecordTime: Date?
  public let weeklyRecordCountsInChronologicalOrder: [ArchiveWeeklyRecordCount]
  public let undatedRecordCount: UInt64

  public init(
    oldestArchivedRecordTime: Date?,
    weeklyRecordCountsInChronologicalOrder: [ArchiveWeeklyRecordCount],
    undatedRecordCount: UInt64
  ) {
    self.oldestArchivedRecordTime = oldestArchivedRecordTime
    self.weeklyRecordCountsInChronologicalOrder = weeklyRecordCountsInChronologicalOrder
    self.undatedRecordCount = undatedRecordCount
  }
}

public struct TrawlerStatus: Sendable, Equatable, Identifiable {
  public let registeredTrawlerManifest: RegisteredTrawlerManifest
  public let archiveContentCountsAfterLastSuccessfullyCompletedUpdate:
    [ArchiveContentCountAfterLastSuccessfullyCompletedUpdate]
  public let lastSuccessfullyCompletedArchiveUpdateTime: Date?
  public let newestArchivedRecordTime: Date?
  public let trawlerArchiveCanAnswerCurrentCommands: Bool
  public let sourceAppSyncLiveness: SourceAppSyncLiveness
  public let archiveLiveSyncCredentialStatus: ArchiveLiveSyncCredentialStatus
  public let archiveWeeklyHistory: ArchiveWeeklyHistory?
  public let firstConsecutiveArchiveUpdateFailureTime: Date?

  public var id: RegisteredTrawlerIdentity {
    registeredTrawlerManifest.registeredTrawler
  }

  /// Ongoing consecutive update failure timestamp only when the archive would
  /// otherwise report as working, matching the CLI renderer's precedence.
  public var ongoingArchiveUpdateFailureTimeReplacingWorkingStatus: Date? {
    guard trawlerArchiveCanAnswerCurrentCommands else { return nil }
    switch archiveLiveSyncCredentialStatus {
    case .requiresSignedApp, .notConnected:
      return nil
    case .available, .notApplicable:
      break
    }
    if sourceAppSyncLiveness == .sourceAppNotRunning {
      return nil
    }
    return firstConsecutiveArchiveUpdateFailureTime
  }

  public init(
    registeredTrawlerManifest: RegisteredTrawlerManifest,
    archiveContentCountsAfterLastSuccessfullyCompletedUpdate:
      [ArchiveContentCountAfterLastSuccessfullyCompletedUpdate],
    lastSuccessfullyCompletedArchiveUpdateTime: Date?,
    newestArchivedRecordTime: Date?,
    trawlerArchiveCanAnswerCurrentCommands: Bool,
    sourceAppSyncLiveness: SourceAppSyncLiveness,
    archiveLiveSyncCredentialStatus: ArchiveLiveSyncCredentialStatus,
    archiveWeeklyHistory: ArchiveWeeklyHistory? = nil,
    firstConsecutiveArchiveUpdateFailureTime: Date? = nil
  ) {
    self.registeredTrawlerManifest = registeredTrawlerManifest
    self.archiveContentCountsAfterLastSuccessfullyCompletedUpdate =
      archiveContentCountsAfterLastSuccessfullyCompletedUpdate
    self.lastSuccessfullyCompletedArchiveUpdateTime = lastSuccessfullyCompletedArchiveUpdateTime
    self.newestArchivedRecordTime = newestArchivedRecordTime
    self.trawlerArchiveCanAnswerCurrentCommands = trawlerArchiveCanAnswerCurrentCommands
    self.sourceAppSyncLiveness = sourceAppSyncLiveness
    self.archiveLiveSyncCredentialStatus = archiveLiveSyncCredentialStatus
    self.archiveWeeklyHistory = archiveWeeklyHistory
    self.firstConsecutiveArchiveUpdateFailureTime = firstConsecutiveArchiveUpdateFailureTime
  }
}

public struct FederatedTrawlerStatusOperation: Sendable, Equatable {
  public let trawlerStatuses: [TrawlerStatus]
  public let operationFailures: [TrawlerOperationFailure]
  public let trawlersSkippedFromOperation: [TrawlerSkippedFromOperation]
  public let outcome: OperationOutcome
  public let registeredTrawlerCatalog: [RegisteredTrawlerCatalogEntry]
  public let keepSourceAppsRunningForAutomaticUpdates: Bool
}

public struct SearchPersonFilterResolution: Sendable, Equatable {
  public let personFilterText: String
  public let resolvedExactPersonFilterIdentifiers: [ExactPersonFilterIdentifier]
}

public struct SearchMatchTextFragment: Sendable, Equatable, Identifiable {
  public let searchMatchTextFragmentContent: String
  public let searchMatchTextFragmentMatchesSearchQuery: Bool
  public let displayOrder: Int

  public var id: Int { displayOrder }
}

public struct SearchMatchTextField: Sendable, Equatable, Identifiable {
  public let searchMatchTextFieldName: String
  public let searchMatchTextFragmentsInDisplayOrder: [SearchMatchTextFragment]
  public let displayOrder: Int

  public var id: Int { displayOrder }
}

public struct SearchMatchPresentation: Sendable, Equatable {
  public let matchingRecordAssociatedTime: ArchiveRecordAssociatedTimeForDisplay?
  public let registeredTrawlerDisplayName: String
  public let matchingRecordDisplayName: String
  public let peopleRelatedToMatchingRecord: [PersonRelatedToArchiveRecord]
  public let digitalContainerNamesNearestToBroadest: [String]
  public let physicalPlaceNamesSpecificToBroadest: [String]
  public let searchMatchTextFieldsInDisplayOrder: [SearchMatchTextField]
  public let matchingRecordKindDisplayName: String
}

public struct SearchMatchIdentifier: Sendable, Hashable {
  public let trawlLink: GloballyRoutableTrawlLink
  public let recordAnchor: RecordAnchorIdentifier

  public init(
    trawlLink: GloballyRoutableTrawlLink,
    recordAnchor: RecordAnchorIdentifier
  ) {
    self.trawlLink = trawlLink
    self.recordAnchor = recordAnchor
  }
}

public struct SearchMatch: Sendable, Equatable, Identifiable {
  public let trawlLink: GloballyRoutableTrawlLink
  public let recordAnchor: RecordAnchorIdentifier
  public let searchMatchPresentation: SearchMatchPresentation
  /// The record does not hold the search words. A local model judged its text
  /// close in meaning to them.
  public let recordIsSimilarInMeaningWithoutMatchingSearchWords: Bool

  public var id: SearchMatchIdentifier {
    SearchMatchIdentifier(
      trawlLink: trawlLink,
      recordAnchor: recordAnchor)
  }

  public var registeredTrawler: RegisteredTrawlerIdentity? {
    parseGloballyRoutableTrawlLink(trawlLink)?.registeredTrawler
  }

  public var title: String {
    searchMatchPresentation.matchingRecordDisplayName
  }

  public var matchingRecordKindDisplayName: String {
    searchMatchPresentation.matchingRecordKindDisplayName
  }

  public var time: Date? {
    switch searchMatchPresentation.matchingRecordAssociatedTime {
    case .exactTime(let exactTime), .calendarDate(let exactTime):
      exactTime
    case nil:
      nil
    }
  }

  public var associatedTimeHasNoTimeOfDay: Bool {
    if case .calendarDate = searchMatchPresentation.matchingRecordAssociatedTime {
      return true
    }
    return false
  }
}

public struct TrawlerSearchResult: Sendable, Equatable {
  public let registeredTrawler: RegisteredTrawlerIdentity
  public let registeredTrawlerDisplayName: String
  public let searchPersonFilterResolution: SearchPersonFilterResolution?
  public let searchMatchesFromTrawlerInDisplayOrder: [SearchMatch]
  public let totalSearchMatches: UInt64
  public let totalSearchMatchesIsLowerBound: Bool
  public let moreSearchMatchesExist: Bool
}

public struct TrawlArchiveSearchRequest: Sendable, Equatable {
  public static let defaultMaximumReturnedSearchMatchCount: UInt32 = 50
  public static let pageStepSize: UInt32 = 50
  public static let maximumSupportedSearchMatchCount: UInt32 = 500

  public let searchQueryText: String
  public let onlySearchThisRegisteredTrawler: RegisteredTrawlerIdentity?
  public let earliestMatchingArchiveRecordTimeInclusive: Date?
  public let latestMatchingArchiveRecordTimeInclusive: Date?
  public let maximumReturnedSearchMatchCount: UInt32

  public init(
    searchQueryText: String = "",
    onlySearchThisRegisteredTrawler: RegisteredTrawlerIdentity? = nil,
    earliestMatchingArchiveRecordTimeInclusive: Date? = nil,
    latestMatchingArchiveRecordTimeInclusive: Date? = nil,
    maximumReturnedSearchMatchCount: UInt32 = Self.defaultMaximumReturnedSearchMatchCount
  ) {
    self.searchQueryText = searchQueryText
    self.onlySearchThisRegisteredTrawler = onlySearchThisRegisteredTrawler
    self.earliestMatchingArchiveRecordTimeInclusive = earliestMatchingArchiveRecordTimeInclusive
    self.latestMatchingArchiveRecordTimeInclusive = latestMatchingArchiveRecordTimeInclusive
    self.maximumReturnedSearchMatchCount = maximumReturnedSearchMatchCount
  }
}

public struct FederatedTrawlerSearchOperation: Sendable, Equatable {
  public let trawlerSearchResults: [TrawlerSearchResult]
  public let searchMatchesInDisplayOrder: [SearchMatch]
  public let operationFailures: [TrawlerOperationFailure]
  public let trawlersSkippedFromOperation: [TrawlerSkippedFromOperation]
  public let outcome: OperationOutcome
  public let resultLimit: UInt32
  public let moreSearchMatchesExist: Bool
}
