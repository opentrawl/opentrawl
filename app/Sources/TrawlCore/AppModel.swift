import Foundation
import Observation
import PermissionGuide
import TrawlClient

public enum HomePhase: Sendable, Equatable {
  case loading
  case ready
  case partial
  case timedOut
  case failed(String)
}

public enum TrawlerArchiveUpdateProgressState: Sendable, Equatable {
  case waiting
  case building
  case finalising
  case finished
  case failed(String)
}

@MainActor
@Observable
public final class AppModel {
  private static let automaticUpdateInterval: Duration = .seconds(3_600)

  private let client: any TrawlClient
  private let prepareSourceAppsForUpdate: @MainActor ([RegisteredTrawlerManifest]) async -> Void

  public private(set) var phase: HomePhase = .loading
  public private(set) var trawlerStatuses: [TrawlerStatus] = []
  public private(set) var registeredTrawlerCatalog: [RegisteredTrawlerCatalogEntry] = []
  public private(set) var keepSourceAppsRunningForAutomaticUpdates = false
  public private(set) var statusOperationFailures: [TrawlerOperationFailure] = []
  public private(set) var trawlersSkippedFromStatus: [TrawlerSkippedFromOperation] = []
  public private(set) var statusRefreshFailure: String?
  public private(set) var isUpdating = false
  public private(set) var lastSuccessfullyCompletedArchiveUpdateTime: Date?
  public private(set) var trawlerArchiveUpdateResults: [TrawlerArchiveUpdateResult] = []
  public private(set) var updateOperationFailures: [TrawlerOperationFailure] = []
  public private(set) var updateProgress:
    [RegisteredTrawlerIdentity: TrawlerArchiveUpdateProgressState] = [:]
  public private(set) var diskAccess: FullDiskAccessStatus = .undetermined
  public private(set) var fullDiskAccessChoice: FullDiskAccessChoice
  private var refreshGeneration: UInt64 = 0
  private var hostRevision: UInt64 = 0
  private var updateStopRevision: UInt64 = 0
  private var runningUpdateRequest: Task<FederatedTrawlerArchiveUpdateOperation, Error>?
  private var updateStartTimes: [RegisteredTrawlerIdentity: ContinuousClock.Instant] = [:]
  private let defaults: UserDefaults

  public var restingTrawlers: [RestingTrawler] {
    let runtimeTrawlers = TrawlerRestingCopy.trawlers(
      from: trawlerStatuses,
      failures: statusOperationFailures,
      trawlersSkippedFromOperation: trawlersSkippedFromStatus
    )
    let byID = Dictionary(
      runtimeTrawlers.map { ($0.id, $0) },
      uniquingKeysWith: { _, latest in latest }
    )
    return displayedTrawlers.compactMap { byID[$0] }
  }

  public var displayedTrawlers: [RegisteredTrawlerIdentity] {
    registeredTrawlerCatalog.map(\.id)
  }

  /// The apps an update copies: every app the helper offers, except those not
  /// installed on this Mac and the ones the person left out of Full Disk Access.
  public func trawlersToUpdate(
    excluding unavailableTrawlers: Set<RegisteredTrawlerIdentity>
  ) -> [RegisteredTrawlerIdentity] {
    registeredTrawlerCatalog
      .filter {
        $0.registeredTrawlerReleaseState == .available && $0.registeredTrawlerIsEnabled
          && !unavailableTrawlers.contains($0.id)
          && !(fullDiskAccessChoice == .leftOut
            && AppOperabilityState.fullDiskAccessTrawlerIDs.contains(
              $0.id.registeredTrawlerIdentity))
      }
      .map(\.id)
  }

  /// The apps that no update has copied or failed to copy since OpenTrawl opened.
  public func trawlersNotYetUpdated(
    among registeredTrawlers: [RegisteredTrawlerIdentity]
  ) -> [RegisteredTrawlerIdentity] {
    registeredTrawlers.filter { updateProgress[$0] == nil }
  }

  public func catalogEntry(
    for registeredTrawler: RegisteredTrawlerIdentity
  ) -> RegisteredTrawlerCatalogEntry? {
    registeredTrawlerCatalog.first { $0.id == registeredTrawler }
  }

  public func manifest(
    for registeredTrawler: RegisteredTrawlerIdentity
  ) -> RegisteredTrawlerManifest? {
    catalogEntry(for: registeredTrawler)?.registeredTrawlerManifest
  }

  public var needsFullDiskAccessRecovery: Bool {
    if fullDiskAccessChoice == .leftOut { return false }
    if diskAccess == .denied { return true }
    return diskAccess != .granted
      && (statusOperationFailures + updateOperationFailures).contains {
        $0.failureCode == .permission
      }
  }

  public func setFullDiskAccessChoice(_ choice: FullDiskAccessChoice) {
    fullDiskAccessChoice = choice
    choice.save(to: defaults)
  }

  public var fullDiskAccessTrawlers: [RegisteredTrawlerIdentity] {
    (statusOperationFailures.filter { $0.failureCode == .permission }
      .map(\.failedTrawler)
      + updateOperationFailures.filter { $0.failureCode == .permission }
        .map(\.failedTrawler))
      .reduce(into: []) { registeredTrawlers, registeredTrawler in
        if !registeredTrawlers.contains(registeredTrawler) {
          registeredTrawlers.append(registeredTrawler)
        }
      }
  }

  public var blockingFailureMessage: String? {
    guard restingTrawlers.isEmpty else { return nil }
    switch phase {
    case .failed(let message):
      return message
    case .timedOut:
      return statusRefreshFailure ?? "Trawler status checks timed out."
    case .loading, .ready, .partial:
      return nil
    }
  }

  public init(
    client: any TrawlClient,
    defaults: UserDefaults = .standard,
    prepareSourceAppsForUpdate: @MainActor @escaping ([RegisteredTrawlerManifest]) async -> Void = {
      _ in
    }
  ) {
    self.client = client
    self.defaults = defaults
    self.fullDiskAccessChoice = FullDiskAccessChoice.load(from: defaults)
    self.prepareSourceAppsForUpdate = prepareSourceAppsForUpdate
  }

  public func clearForConnectionSwitch() {
    hostRevision &+= 1
    refreshGeneration &+= 1
    isUpdating = false
    phase = .loading
    trawlerStatuses = []
    registeredTrawlerCatalog = []
    keepSourceAppsRunningForAutomaticUpdates = false
    statusOperationFailures = []
    trawlersSkippedFromStatus = []
    statusRefreshFailure = nil
    lastSuccessfullyCompletedArchiveUpdateTime = nil
    trawlerArchiveUpdateResults = []
    updateOperationFailures = []
    updateProgress = [:]
  }

  public func refresh() async {
    refreshGeneration &+= 1
    let generation = refreshGeneration
    if trawlerStatuses.isEmpty {
      phase = .loading
    }
    do {
      let response = try await client.status()
      guard generation == refreshGeneration else { return }
      applyStatus(response)
    } catch is CancellationError {
      return
    } catch TrawlClientError.cancelled {
      return
    } catch TrawlClientError.remoteAuthenticationRequired {
      guard generation == refreshGeneration else { return }
      let message = TrawlClientError.remoteAuthenticationRequired.localizedDescription
      trawlerStatuses = []
      registeredTrawlerCatalog = []
      statusOperationFailures = []
      trawlersSkippedFromStatus = []
      statusRefreshFailure = message
      phase = .failed(message)
    } catch TrawlClientError.timedOut {
      guard generation == refreshGeneration else { return }
      statusRefreshFailure = "Trawler status checks timed out."
      phase = .timedOut
    } catch {
      guard generation == refreshGeneration else { return }
      let message = error.localizedDescription
      statusRefreshFailure = message
      phase = .failed(message)
    }
  }

  private func applyStatus(_ response: FederatedTrawlerStatusOperation) {
    trawlerStatuses = response.trawlerStatuses
    registeredTrawlerCatalog = response.registeredTrawlerCatalog
    keepSourceAppsRunningForAutomaticUpdates = response.keepSourceAppsRunningForAutomaticUpdates
    statusOperationFailures = response.operationFailures
    trawlersSkippedFromStatus = response.trawlersSkippedFromOperation
    statusRefreshFailure = nil
    if response.outcome == .failed, !response.operationFailures.isEmpty,
      response.operationFailures.allSatisfy({ $0.failureCode == .timeout })
    {
      phase = .timedOut
    } else if response.outcome == .failed {
      phase = .failed(
        response.operationFailures.first?.failureMessage
          ?? "No trawler status check succeeded.")
    } else if response.outcome == .partial {
      phase = .partial
    } else {
      phase = .ready
    }
  }

  /// Stops the running update and every update that waits for it.
  public func stopUpdates() {
    updateStopRevision &+= 1
    runningUpdateRequest?.cancel()
  }

  /// An update asked for during another one starts when that one ends. It leaves
  /// out the apps that an update has started on in the meantime.
  public func updateNow(registeredTrawlers: [RegisteredTrawlerIdentity]) async {
    let requestTime = ContinuousClock.now
    let originatingHostRevision = hostRevision
    let originatingUpdateStopRevision = updateStopRevision
    while isUpdating {
      do {
        try await Task.sleep(for: .milliseconds(500))
      } catch {
        return
      }
    }
    guard hostRevision == originatingHostRevision,
      updateStopRevision == originatingUpdateStopRevision
    else { return }
    let requestedTrawlers = registeredTrawlers.filter {
      updateStartTimes[$0].map { $0 < requestTime } ?? true
    }
    guard !requestedTrawlers.isEmpty else { return }
    // Record disk access so the UI can surface optional Full Disk Access
    // recovery without blocking zero-FDA apps from updating.
    _ = checkDiskAccess()
    isUpdating = true
    let previousUpdateResults = trawlerArchiveUpdateResults
    let previousUpdateFailures = updateOperationFailures
    let previousUpdateProgress = updateProgress
    trawlerArchiveUpdateResults.removeAll {
      requestedTrawlers.contains($0.registeredTrawler)
    }
    updateOperationFailures.removeAll {
      requestedTrawlers.contains($0.failedTrawler)
    }
    for registeredTrawler in requestedTrawlers {
      updateProgress[registeredTrawler] = .waiting
      updateStartTimes[registeredTrawler] = .now
    }
    defer {
      if hostRevision == originatingHostRevision {
        isUpdating = false
      }
    }

    do {
      if keepSourceAppsRunningForAutomaticUpdates {
        let manifestsRequiringRunningSourceApp = requestedTrawlers.compactMap { trawlerIdentity in
          let trawlerManifest = manifest(for: trawlerIdentity)
          return trawlerManifest?.sourceFreshnessDependency == .sourceAppRunning
            ? trawlerManifest : nil
        }
        if !manifestsRequiringRunningSourceApp.isEmpty {
          await prepareSourceAppsForUpdate(manifestsRequiringRunningSourceApp)
        }
      }
      guard hostRevision == originatingHostRevision else { return }
      guard updateStopRevision == originatingUpdateStopRevision else { throw CancellationError() }
      let result = try await updateWithProgress(
        registeredTrawlers: requestedTrawlers,
        originatingHostRevision: originatingHostRevision
      )
      guard hostRevision == originatingHostRevision else { return }
      trawlerArchiveUpdateResults = mergeUpdateResults(
        trawlerArchiveUpdateResults,
        replacing: result.trawlerArchiveUpdateResults)
      updateOperationFailures = mergeFailures(
        updateOperationFailures,
        replacing: result.operationFailures)
      for trawlerArchiveUpdateResult in result.trawlerArchiveUpdateResults {
        updateProgress[trawlerArchiveUpdateResult.registeredTrawler] =
          progressState(for: trawlerArchiveUpdateResult)
      }
      for operationFailure in result.operationFailures {
        updateProgress[operationFailure.failedTrawler] =
          .failed(operationFailure.failureMessage)
      }
      if result.operationFailures.contains(where: { $0.failureCode == .alreadyUpdating }) {
        trawlerArchiveUpdateResults = previousUpdateResults
        updateOperationFailures = previousUpdateFailures
        updateProgress = previousUpdateProgress
        return
      }
      let archiveUpdateCompletionTime = result.trawlerArchiveUpdateResults.isEmpty ? nil : Date()
      if result.operationFailures.contains(where: { $0.failureCode == .permission }) {
        checkDiskAccess()
      }
      await refresh()
      guard hostRevision == originatingHostRevision else { return }
      // Published after the closing status refresh so the home toolbar's
      // completion confirmation starts when the update visibly ends.
      if let archiveUpdateCompletionTime {
        lastSuccessfullyCompletedArchiveUpdateTime = archiveUpdateCompletionTime
      }
    } catch is CancellationError {
      guard hostRevision == originatingHostRevision else { return }
      trawlerArchiveUpdateResults = previousUpdateResults
      updateOperationFailures = previousUpdateFailures
      updateProgress = previousUpdateProgress
      return
    } catch TrawlClientError.cancelled {
      guard hostRevision == originatingHostRevision else { return }
      trawlerArchiveUpdateResults = previousUpdateResults
      updateOperationFailures = previousUpdateFailures
      updateProgress = previousUpdateProgress
      return
    } catch {
      guard hostRevision == originatingHostRevision else { return }
      for registeredTrawler in requestedTrawlers {
        switch updateProgress[registeredTrawler] {
        case .waiting, .building, .finalising:
          updateProgress[registeredTrawler] =
            .failed(error.localizedDescription)
        case .finished, .failed, .none:
          break
        }
      }
    }
  }

  private var initialAutomaticUpdateDelay: Duration {
    guard let lastUpdateTime = lastSuccessfullyCompletedArchiveUpdateTime else {
      return .zero
    }
    let elapsed = Duration.seconds(Date().timeIntervalSince(lastUpdateTime))
    guard elapsed < Self.automaticUpdateInterval else { return .zero }
    return Self.automaticUpdateInterval - elapsed
  }

  public func runAutomaticUpdateLoop(
    registeredTrawlers: [RegisteredTrawlerIdentity]
  ) async {
    guard !registeredTrawlers.isEmpty else { return }
    // The first round is due immediately so the archive updates on launch.
    // After a recent successful update, such as the onboarding build that
    // just finished, the loop instead waits out the rest of the hour. Apps
    // turned on since then were not in that update, so they start now.
    var delay = initialAutomaticUpdateDelay
    let notYetUpdated = trawlersNotYetUpdated(among: registeredTrawlers)
    if delay > .zero, !notYetUpdated.isEmpty {
      await updateNow(registeredTrawlers: notYetUpdated)
    }
    while true {
      do {
        try await Task.sleep(for: delay)
      } catch {
        return
      }
      await updateNow(registeredTrawlers: registeredTrawlers)
      delay = Self.automaticUpdateInterval
    }
  }

  private func updateWithProgress(
    registeredTrawlers: [RegisteredTrawlerIdentity],
    originatingHostRevision: UInt64
  ) async throws -> FederatedTrawlerArchiveUpdateOperation {
    let client = self.client
    let (events, continuation) = AsyncStream<TrawlerArchiveUpdateProgress>.makeStream()
    let task = Task<FederatedTrawlerArchiveUpdateOperation, Error> {
      defer { continuation.finish() }
      return try await client.update(
        registeredTrawlers: registeredTrawlers
      ) { event in
        continuation.yield(event)
      }
    }
    runningUpdateRequest = task
    return try await withTaskCancellationHandler {
      for await event in events {
        guard hostRevision == originatingHostRevision else { continue }
        applyUpdateProgress(event)
      }
      return try await task.value
    } onCancel: {
      task.cancel()
    }
  }

  private func applyUpdateProgress(_ progress: TrawlerArchiveUpdateProgress) {
    switch progress {
    case .building(let updatingTrawler):
      updateProgress[updatingTrawler] = .building
    case .finalising(let updatingTrawler):
      updateProgress[updatingTrawler] = .finalising
    }
  }

  private func progressState(
    for result: TrawlerArchiveUpdateResult
  ) -> TrawlerArchiveUpdateProgressState {
    .finished
  }

  private func mergeUpdateResults(
    _ existing: [TrawlerArchiveUpdateResult],
    replacing replacements: [TrawlerArchiveUpdateResult]
  ) -> [TrawlerArchiveUpdateResult] {
    let replacementIDs = Set(replacements.map(\.registeredTrawler))
    return existing.filter {
      !replacementIDs.contains($0.registeredTrawler)
    } + replacements
  }

  private func mergeFailures(
    _ existing: [TrawlerOperationFailure],
    replacing replacements: [TrawlerOperationFailure]
  ) -> [TrawlerOperationFailure] {
    let replacementIDs = Set(replacements.map(\.failedTrawler))
    return existing.filter {
      !replacementIDs.contains($0.failedTrawler)
    } + replacements
  }

  public func permissionChanged() async {
    checkDiskAccess()
    await refresh()
  }

  public func recoverFullDiskAccess(
    registeredTrawlers: [RegisteredTrawlerIdentity]
  ) async {
    let permissionFailureIDs = Set(
      (statusOperationFailures + updateOperationFailures)
        .filter { $0.failureCode == .permission }
        .map(\.failedTrawler)
    )
    await permissionChanged()
    guard !needsFullDiskAccessRecovery else { return }
    let retryTrawlers = registeredTrawlers.filter {
      permissionFailureIDs.contains($0)
    }
    if !retryTrawlers.isEmpty {
      await updateNow(registeredTrawlers: retryTrawlers)
    }
  }

  @discardableResult
  public func checkDiskAccess() -> FullDiskAccessStatus {
    let status = currentFullDiskAccessStatus()
    diskAccess = status
    return status
  }
}
