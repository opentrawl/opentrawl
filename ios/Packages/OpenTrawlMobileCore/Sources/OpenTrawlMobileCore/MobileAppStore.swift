import Foundation
import Observation
import OSLog
import TrawlClient
import TrawlSearchCore

#if canImport(HealthKit)
import HealthKit
#endif

/// `opentrawl://pair?host=<server address>&token=<access token>` parsed from a
/// deep link, pasted string, or QR code scan.
public struct HomeArchivePairRequest: Identifiable, Equatable, Sendable {
    public let serverAddress: String
    public let bearerToken: String
    public var id: String { serverAddress }

    public init(serverAddress: String, bearerToken: String) {
        self.serverAddress = serverAddress
        self.bearerToken = bearerToken
    }

    public init?(url: URL) {
        guard url.scheme == "opentrawl", url.host() == "pair",
              let items = URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems,
              let address = items.first(where: { $0.name == "host" })?.value, !address.isEmpty else {
            return nil
        }
        self.serverAddress = address
        self.bearerToken = items.first { $0.name == "token" }?.value ?? ""
    }

    public init?(text: String) {
        guard let range = text.range(of: #"opentrawl://pair\?\S+"#, options: .regularExpression),
              let url = URL(string: String(text[range])) else {
            return nil
        }
        self.init(url: url)
    }
}

/// Summary of one trawler on the connected home archive, ready for SwiftUI and
/// Stebe scenarios.
public struct HomeArchiveSourceSummary: Identifiable, Equatable, Sendable {
    public let id: RegisteredTrawlerIdentity
    public let displayName: String
    public let symbolName: String
    public let accentColorHex: String
    public let itemCount: UInt64
    public let weeklyHistory: ArchiveWeeklyHistory?
    public let lastUpdateTime: Date?

    public var isDated: Bool { id.registeredTrawlerIdentity != "contacts" }

    public init(
        id: RegisteredTrawlerIdentity,
        displayName: String,
        symbolName: String,
        accentColorHex: String,
        itemCount: UInt64,
        weeklyHistory: ArchiveWeeklyHistory? = nil,
        lastUpdateTime: Date? = nil
    ) {
        self.id = id
        self.displayName = displayName
        self.symbolName = symbolName
        self.accentColorHex = accentColorHex
        self.itemCount = itemCount
        self.weeklyHistory = weeklyHistory
        self.lastUpdateTime = lastUpdateTime
    }

    public static func summaries(from status: FederatedTrawlerStatusOperation?) -> [HomeArchiveSourceSummary] {
        (status?.trawlerStatuses ?? []).map { trawler in
            let manifest = trawler.registeredTrawlerManifest
            let contentCount = trawler.archiveContentCountsAfterLastSuccessfullyCompletedUpdate
                .reduce(UInt64(0)) { $0 + $1.archiveContentCount }
            let historyCount = trawler.archiveWeeklyHistory.map { history in
                history.weeklyRecordCountsInChronologicalOrder.reduce(history.undatedRecordCount) { $0 + $1.recordCount }
            } ?? 0
            return HomeArchiveSourceSummary(
                id: trawler.id,
                displayName: manifest.registeredTrawlerDisplayName,
                symbolName: manifest.trawlerBranding?.symbolName ?? "shippingbox.fill",
                accentColorHex: manifest.trawlerBranding?.accentColor ?? "#8E8E93",
                itemCount: historyCount > 0 ? historyCount : contentCount,
                weeklyHistory: trawler.archiveWeeklyHistory,
                lastUpdateTime: trawler.lastSuccessfullyCompletedArchiveUpdateTime
            )
        }
    }
}

/// User-facing state of Apple Health collection and upload to the archive home.
public enum HealthSyncDisplayState: Equatable, Sendable {
    case unavailable
    case notEnabled
    case needsHomeConnection
    case syncing(headline: String, detail: String, fraction: Double?)
    case waitingForUnlock(pendingBatches: Int)
    case queuedOffline(pendingBatches: Int, lastError: String?)
    case tokenNeedsIngestPermission(String)
    case upToDate(summary: HealthIngestDeliverySummary)
    case failed(String)
}

/// Primary tabs in the mobile app.
public enum MobileAppTab: String, Hashable, Sendable {
    case homeArchive
    case healthPush
}

/// Pure in-memory home transport for deterministic Stebe UI scenario builds
/// with zero DNS or network traffic.
private struct StebeSampleHomeTransport: RemoteArchiveHomeTransport {
    let endpointConfiguration: RemoteArchiveEndpointConfiguration
    let sampleStatus: FederatedTrawlerStatusOperation

    func status() async throws -> FederatedTrawlerStatusOperation {
        sampleStatus
    }

    func update(
        registeredTrawlers: [RegisteredTrawlerIdentity],
        progress: @escaping @Sendable (TrawlerArchiveUpdateProgress) -> Void
    ) async throws -> FederatedTrawlerArchiveUpdateOperation {
        throw TrawlClientError.remoteArchiveReadOnly
    }

    func search(_ request: TrawlArchiveSearchRequest) async throws -> FederatedTrawlerSearchOperation {
        FederatedTrawlerSearchOperation(resultLimit: request.maximumReturnedSearchMatchCount)
    }

    func open(link: GloballyRoutableTrawlLink, anchor: RecordAnchorIdentifier) async throws -> OpenResponse {
        throw TrawlClientError.remoteServerUnreachable("Preview mode does not open live records.")
    }

    func photoImageData(for link: GloballyRoutableTrawlLink) async throws -> Data? {
        nil
    }

    func ingestHealthBatch(
        _ batch: Trawl_Health_HealthKitExportBatch
    ) async throws -> Trawl_Health_HealthKitExportBatchIngestResponse {
        var response = Trawl_Health_HealthKitExportBatchIngestResponse()
        response.stagedImportBatchIdentifier = batch.clientBatchIdentifier
        return response
    }
}

/// Single headless, Stebe-ready `@Observable` root store owning:
/// 1. Home archive connection (status, search, open, full-resolution photo cache).
/// 2. Apple Health collection into the durable protobuf outbox + push to home.
///
/// Contains zero SwiftUI or UIKit view dependencies so it can be unit-tested on
/// macOS, driven deterministically inside Stebe scenarios, and bound cleanly to
/// both the current iOS UI and a future Stebe-built UI.
@MainActor @Observable
public final class MobileAppStore {
    public static let defaultSuggestedServerAddress = "http://your-mac.your-tailnet.ts.net:7391"
    private static let savedServerAddressKey = "OpenTrawlHomeArchiveServerAddress"
    private static let healthEnabledKey = "OpenTrawlHealthPushEnabled"
    private static let healthWaitingForUnlockKey = "OpenTrawlHealthWaitingForUnlock"
    nonisolated private static let logger = Logger(subsystem: "org.opentrawl.ios", category: "mobile-store")

    // MARK: Navigation & connection state

    public var selectedTab: MobileAppTab = .homeArchive
    public var pendingPairRequest: HomeArchivePairRequest?
    public var requestedSearchQuery: String?

    public private(set) var serverBaseURL: URL?
    public private(set) var transport: (any RemoteArchiveHomeTransport)?
    public private(set) var homeStatus: FederatedTrawlerStatusOperation?
    public private(set) var homeSources: [HomeArchiveSourceSummary] = []
    public private(set) var homeStatusError: String?
    public private(set) var isRefreshingHomeStatus = false

    // MARK: Apple Health push state

    public private(set) var isHealthAvailable = false
    public private(set) var isHealthPushEnabled = false
    public private(set) var isHealthSyncRunning = false
    public private(set) var healthSyncHeadline = ""
    public private(set) var healthSyncDetail = ""
    public private(set) var healthSyncFraction: Double?
    public private(set) var healthSyncError: String?
    public private(set) var healthWaitingForUnlock = false
    public private(set) var healthDeliverySummary = HealthIngestDeliverySummary()

    // MARK: Dependencies

    private let credentialStore: any SecretCredentialStore
    private let userDefaults: UserDefaults
    private let transportFactory: @Sendable (RemoteArchiveEndpointConfiguration) -> any RemoteArchiveHomeTransport
    private let photoCache: RemotePhotoDiskCache
    private let healthOutbox: DurableHealthIngestOutbox?
    private let healthAnchorStore: HealthKitAnchorStore?
    private let deviceDisplayName: String
    private let isSamplePreviewStore: Bool

    #if canImport(HealthKit)
    private let healthStore: HKHealthStore?
    private var observingHealthKit = false
    #endif

    public init(
        credentialStore: any SecretCredentialStore = KeychainSecretCredentialStore(),
        userDefaults: UserDefaults = .standard,
        storageDirectoryURL: URL? = nil,
        cacheDirectoryURL: URL? = nil,
        deviceDisplayName: String = "iPhone",
        isSamplePreviewStore: Bool = false,
        transportFactory: @escaping @Sendable (RemoteArchiveEndpointConfiguration) -> any RemoteArchiveHomeTransport = {
            HTTPTrawlClient(configuration: $0)
        }
    ) {
        self.credentialStore = credentialStore
        self.userDefaults = userDefaults
        self.deviceDisplayName = deviceDisplayName
        self.isSamplePreviewStore = isSamplePreviewStore
        self.transportFactory = transportFactory

        let resolvedStorage = storageDirectoryURL ?? Self.defaultApplicationSupportDirectory()
        let resolvedCache = cacheDirectoryURL ?? Self.defaultCachesDirectory()
        self.photoCache = RemotePhotoDiskCache(
            cacheDirectoryURL: resolvedCache.appendingPathComponent("opentrawl-remote-photos", isDirectory: true)
        )
        self.healthOutbox = try? DurableHealthIngestOutbox(
            baseDirectoryURL: resolvedStorage.appendingPathComponent("opentrawl-mobile-outbox", isDirectory: true)
        )
        self.healthAnchorStore = try? HealthKitAnchorStore(
            baseDirectoryURL: resolvedStorage.appendingPathComponent("opentrawl-mobile-outbox", isDirectory: true)
        )

        #if canImport(HealthKit)
        let healthAvailable = HKHealthStore.isHealthDataAvailable()
        self.isHealthAvailable = healthAvailable
        self.healthStore = healthAvailable ? HKHealthStore() : nil
        #else
        self.isHealthAvailable = false
        #endif

        self.isHealthPushEnabled = userDefaults.bool(forKey: Self.healthEnabledKey)
        self.healthWaitingForUnlock = userDefaults.bool(forKey: Self.healthWaitingForUnlockKey)

        if let savedAddress = userDefaults.string(forKey: Self.savedServerAddressKey),
           let url = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: savedAddress) {
            self.serverBaseURL = url
            if let token = savedToken(for: url) {
                self.transport = transportFactory(
                    RemoteArchiveEndpointConfiguration(serverBaseURL: url, bearerToken: token)
                )
            }
        }
    }

    // MARK: Computed presentation properties

    public var homeHostName: String {
        serverBaseURL.map(RemoteArchiveEndpointConfiguration.shortDisplayHostName(for:)) ?? "Mac"
    }

    public var homeTabTitle: String {
        let words = homeHostName.split(whereSeparator: { $0 == "-" || $0 == "_" }).map(String.init)
        guard let first = words.first, transport != nil else { return "Mac" }
        return ([first.prefix(1).uppercased() + first.dropFirst()] + words.dropFirst()).joined(separator: " ")
    }

    public var isConnectedToHome: Bool { transport != nil }

    public var healthSyncState: HealthSyncDisplayState {
        guard isHealthAvailable else { return .unavailable }
        if isHealthSyncRunning {
            return .syncing(headline: healthSyncHeadline, detail: healthSyncDetail, fraction: healthSyncFraction)
        }
        guard isHealthPushEnabled else { return .notEnabled }
        if healthDeliverySummary.tokenRejectedForIngest {
            return .tokenNeedsIngestPermission(
                healthDeliverySummary.lastUploadFailureMessage
                    ?? "Create a pairing token with --ingest=health on your Mac."
            )
        }
        if !isConnectedToHome {
            return .needsHomeConnection
        }
        if healthWaitingForUnlock {
            return .waitingForUnlock(pendingBatches: healthDeliverySummary.pendingBatchCount)
        }
        if let error = healthSyncError {
            return .failed(error)
        }
        if healthDeliverySummary.pendingBatchCount > 0 {
            return .queuedOffline(
                pendingBatches: healthDeliverySummary.pendingBatchCount,
                lastError: healthDeliverySummary.lastUploadFailureMessage
            )
        }
        return .upToDate(summary: healthDeliverySummary)
    }

    // MARK: Deep links

    public func handleDeepLink(_ url: URL) {
        guard url.scheme == "opentrawl",
              let components = URLComponents(url: url, resolvingAgainstBaseURL: false) else {
            return
        }
        switch components.host {
        case "pair":
            guard let request = HomeArchivePairRequest(url: url) else { return }
            selectedTab = .homeArchive
            pendingPairRequest = request
        case "search":
            selectedTab = .homeArchive
            requestedSearchQuery = components.queryItems?.first { $0.name == "q" }?.value
        case "tab":
            if url.lastPathComponent == "health" || url.lastPathComponent == "iphone" {
                selectedTab = .healthPush
            } else {
                selectedTab = .homeArchive
            }
        default:
            break
        }
    }

    // MARK: Home archive connection & media

    public func hasSavedToken(for address: String) -> Bool {
        RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: address)
            .flatMap(savedToken(for:)) != nil
    }

    public func connectHome(address: String, token: String) async throws {
        guard let url = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: address) else {
            throw TrawlClientError.remoteServerURLInvalid
        }
        guard RemoteArchiveEndpointConfiguration.usesEncryptedOrLoopbackTransport(for: url) else {
            throw TrawlClientError.remoteInsecureTransportRejected
        }
        let trimmed = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let effectiveToken = trimmed.isEmpty ? savedToken(for: url) : trimmed else {
            throw TrawlClientError.remoteAuthenticationRequired
        }

        let candidate = transportFactory(
            RemoteArchiveEndpointConfiguration(serverBaseURL: url, bearerToken: effectiveToken)
        )
        let freshStatus = try await candidate.status()

        let writeStatus = credentialStore.writeSecret(Data(effectiveToken.utf8), account: Self.tokenAccount(for: url))
        guard writeStatus == errSecSuccess else {
            throw TrawlClientError.remoteAuthenticationRequired
        }
        if let previous = serverBaseURL, Self.tokenAccount(for: previous) != Self.tokenAccount(for: url) {
            credentialStore.deleteSecret(account: Self.tokenAccount(for: previous))
            await photoCache.clearAll()
        }
        userDefaults.set(url.absoluteString, forKey: Self.savedServerAddressKey)
        serverBaseURL = url
        transport = candidate
        homeStatus = freshStatus
        homeSources = HomeArchiveSourceSummary.summaries(from: freshStatus)
        homeStatusError = nil

        await healthOutbox?.clearFailureState()
        await flushPendingHealthBatches()
    }

    public func forgetHome() {
        if let serverBaseURL {
            credentialStore.deleteSecret(account: Self.tokenAccount(for: serverBaseURL))
        }
        userDefaults.removeObject(forKey: Self.savedServerAddressKey)
        serverBaseURL = nil
        transport = nil
        homeStatus = nil
        homeSources = []
        homeStatusError = nil
        let cache = photoCache
        Task { await cache.clearAll() }
    }

    public func refreshHomeStatus() async {
        await refreshOutboxSummary()
        guard let transport, !isRefreshingHomeStatus else { return }
        isRefreshingHomeStatus = true
        defer { isRefreshingHomeStatus = false }
        do {
            let fresh = try await transport.status()
            homeStatus = fresh
            homeSources = HomeArchiveSourceSummary.summaries(from: fresh)
            homeStatusError = nil
        } catch TrawlClientError.cancelled {
            return
        } catch {
            homeStatusError = error.localizedDescription
        }
    }

    public func makeSearchModel() -> SearchModel? {
        guard let transport else { return nil }
        return SearchModel(client: transport)
    }

    public func loadRemotePhotoData(for link: GloballyRoutableTrawlLink) async -> RemotePhotoDiskCache.PhotoLoadResult {
        guard let transport else {
            return .unavailable("Connect to your archive Mac to view photos.")
        }
        return await photoCache.photoData(for: link, using: transport)
    }

    // MARK: Apple Health push lifecycle

    public func refreshOutboxSummary() async {
        guard !isSamplePreviewStore, let healthOutbox else { return }
        healthDeliverySummary = await healthOutbox.currentSummary()
    }

    public func flushPendingHealthBatches() async {
        guard let healthOutbox, let transport else {
            await refreshOutboxSummary()
            return
        }
        let summary = await healthOutbox.drain(using: transport) { [weak self] progress in
            await MainActor.run {
                self?.healthDeliverySummary = progress
            }
        }
        healthDeliverySummary = summary
    }

    public func enableHealthPushAndSync() async {
        #if canImport(HealthKit)
        guard let healthStore else { return }
        healthSyncError = nil
        do {
            try await healthStore.requestAuthorization(
                toShare: [],
                read: HealthKitExportCollector.allRequestedReadObjectTypes
            )
            userDefaults.set(true, forKey: Self.healthEnabledKey)
            isHealthPushEnabled = true
            startHealthKitBackgroundObservers()
            await syncHealthToHome()
        } catch {
            healthSyncError = error.localizedDescription
        }
        #endif
    }

    public func syncHealthToHome(timeBudget: Duration? = nil) async {
        #if canImport(HealthKit)
        guard let healthStore, let healthOutbox, let healthAnchorStore else { return }
        guard isHealthPushEnabled, !isHealthSyncRunning else { return }

        isHealthSyncRunning = true
        healthSyncError = nil
        setHealthWaitingForUnlock(false)
        healthSyncHeadline = "Reading Apple Health"
        healthSyncDetail = "Daily summaries, workouts, and sleep first"
        healthSyncFraction = 0.02
        defer {
            isHealthSyncRunning = false
            healthSyncFraction = nil
        }

        let collector = HealthKitExportCollector(healthStore: healthStore, deviceName: deviceDisplayName)
        do {
            let passResult = try await collector.collectDeltasIntoOutbox(
                anchorStore: healthAnchorStore,
                outbox: healthOutbox,
                timeBudget: timeBudget,
                onProgress: { [weak self] progress in
                    await MainActor.run {
                        self?.healthSyncHeadline = progress.phaseDescription
                        self?.healthSyncDetail = "\(progress.completedTypeCount) of \(progress.totalTypeCount) types · \(progress.readRecordCount.formatted()) records"
                        self?.healthSyncFraction = progress.completionFraction
                    }
                }
            )
            setHealthWaitingForUnlock(passResult.waitingForDeviceUnlock)
            healthSyncHeadline = "Uploading to \(homeHostName)"
            healthSyncDetail = "Sending queued Health batches"
            await flushPendingHealthBatches()
            if passResult.spooledBatchCount > 0 {
                await refreshHomeStatus()
            }
        } catch is CancellationError {
            await refreshOutboxSummary()
        } catch {
            healthSyncError = error.localizedDescription
            Self.logger.error("health push sync failed: \(error.localizedDescription, privacy: .public)")
        }
        #endif
    }

    public func resetHealthSyncAndBackfill() async {
        try? await healthAnchorStore?.resetAllAnchors()
        await syncHealthToHome()
    }

    public func startHealthKitBackgroundObservers() {
        #if canImport(HealthKit)
        guard let healthStore, !observingHealthKit, isHealthPushEnabled else { return }
        observingHealthKit = true
        for sampleType in HealthKitExportCollector.backgroundObservedSampleTypes {
            let query = HKObserverQuery(sampleType: sampleType, predicate: nil) { [weak self] _, completion, error in
                if let error {
                    Self.logger.error("health observer error: \(error.localizedDescription, privacy: .public)")
                    completion()
                    return
                }
                nonisolated(unsafe) let completion = completion
                Task { @MainActor in
                    await self?.syncHealthToHome(timeBudget: .seconds(20))
                    completion()
                }
            }
            healthStore.execute(query)
            healthStore.enableBackgroundDelivery(for: sampleType, frequency: .hourly) { _, error in
                if let error {
                    Self.logger.error("background delivery registration failed: \(error.localizedDescription, privacy: .public)")
                }
            }
        }
        #endif
    }

    public func handleProtectedDataDidBecomeAvailable() {
        guard healthWaitingForUnlock, isHealthPushEnabled else { return }
        setHealthWaitingForUnlock(false)
        Task { await syncHealthToHome() }
    }

    // MARK: Stebe deterministic sample constructors

    private static func makeIsolatedSampleStore(scenarioID: String) -> MobileAppStore {
        let suiteName = "org.opentrawl.sample.\(scenarioID).\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suiteName) ?? .standard
        let rootDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("stebe-\(scenarioID)-\(UUID().uuidString)", isDirectory: true)
        return MobileAppStore(
            credentialStore: InMemorySecretCredentialStore(),
            userDefaults: defaults,
            storageDirectoryURL: rootDir.appendingPathComponent("storage", isDirectory: true),
            cacheDirectoryURL: rootDir.appendingPathComponent("cache", isDirectory: true),
            isSamplePreviewStore: true
        )
    }

    private static func makeSampleWeeklyHistory(
        weekCount: Int,
        baseCount: UInt64,
        waveStep: UInt64
    ) -> ArchiveWeeklyHistory {
        let now = Date()
        let secondsPerWeek: Int64 = 7 * 86_400
        let latestWeek = Int64(now.timeIntervalSince1970) - secondsPerWeek
        let buckets = (0..<weekCount).reversed().map { offset in
            let weekUnix = latestWeek - Int64(offset) * secondsPerWeek
            let wave = UInt64((offset * 7 + 3) % 11) * waveStep
            return ArchiveWeeklyRecordCount(
                utcWeekStartUnixSeconds: weekUnix,
                recordCount: baseCount + wave
            )
        }
        return ArchiveWeeklyHistory(weeklyRecordCountsInChronologicalOrder: buckets)
    }

    public static func sampleFirstLaunch() -> MobileAppStore {
        let store = makeIsolatedSampleStore(scenarioID: "first-launch")
        store.isHealthAvailable = true
        store.isHealthPushEnabled = false
        return store
    }

    public static func sampleConnectedWithHealthUpToDate(scenarioID: String = "connected") -> MobileAppStore {
        let store = makeIsolatedSampleStore(scenarioID: scenarioID)
        let sampleURL = URL(string: defaultSuggestedServerAddress)!
        let now = Date()
        let statuses: [TrawlerStatus] = [
            TrawlerStatus(
                registeredTrawlerManifest: RegisteredTrawlerManifest(
                    registeredTrawler: RegisteredTrawlerIdentity(registeredTrawlerIdentity: "health"),
                    registeredTrawlerDisplayName: "Health",
                    trawlerBranding: TrawlerBranding(symbolName: "heart.fill", accentColor: "#FF2D55")
                ),
                archiveContentCountsAfterLastSuccessfullyCompletedUpdate: [
                    ArchiveContentCountAfterLastSuccessfullyCompletedUpdate(archiveContentCount: 1_842)
                ],
                lastSuccessfullyCompletedArchiveUpdateTime: now.addingTimeInterval(-180),
                trawlerArchiveCanAnswerCurrentCommands: true,
                sourceAppSyncLiveness: .notApplicable,
                archiveLiveSyncCredentialStatus: .notApplicable,
                archiveWeeklyHistory: makeSampleWeeklyHistory(weekCount: 156, baseCount: 24, waveStep: 4)
            ),
            TrawlerStatus(
                registeredTrawlerManifest: RegisteredTrawlerManifest(
                    registeredTrawler: RegisteredTrawlerIdentity(registeredTrawlerIdentity: "photos"),
                    registeredTrawlerDisplayName: "Photos",
                    trawlerBranding: TrawlerBranding(symbolName: "photo.on.rectangle.angled", accentColor: "#FF9500")
                ),
                archiveContentCountsAfterLastSuccessfullyCompletedUpdate: [
                    ArchiveContentCountAfterLastSuccessfullyCompletedUpdate(archiveContentCount: 41_200)
                ],
                lastSuccessfullyCompletedArchiveUpdateTime: now.addingTimeInterval(-600),
                trawlerArchiveCanAnswerCurrentCommands: true,
                sourceAppSyncLiveness: .notApplicable,
                archiveLiveSyncCredentialStatus: .available,
                archiveWeeklyHistory: makeSampleWeeklyHistory(weekCount: 156, baseCount: 420, waveStep: 85)
            ),
            TrawlerStatus(
                registeredTrawlerManifest: RegisteredTrawlerManifest(
                    registeredTrawler: RegisteredTrawlerIdentity(registeredTrawlerIdentity: "gmail"),
                    registeredTrawlerDisplayName: "Gmail",
                    trawlerBranding: TrawlerBranding(symbolName: "envelope.fill", accentColor: "#EA4335")
                ),
                archiveContentCountsAfterLastSuccessfullyCompletedUpdate: [
                    ArchiveContentCountAfterLastSuccessfullyCompletedUpdate(archiveContentCount: 55_200)
                ],
                lastSuccessfullyCompletedArchiveUpdateTime: now.addingTimeInterval(-900),
                trawlerArchiveCanAnswerCurrentCommands: true,
                sourceAppSyncLiveness: .notApplicable,
                archiveLiveSyncCredentialStatus: .available,
                archiveWeeklyHistory: makeSampleWeeklyHistory(weekCount: 156, baseCount: 680, waveStep: 90)
            ),
        ]
        let sampleOperation = FederatedTrawlerStatusOperation(trawlerStatuses: statuses)

        store.serverBaseURL = sampleURL
        store.transport = StebeSampleHomeTransport(
            endpointConfiguration: RemoteArchiveEndpointConfiguration(
                serverBaseURL: sampleURL,
                bearerToken: "otk_sample"
            ),
            sampleStatus: sampleOperation
        )
        store.homeStatus = sampleOperation
        store.homeSources = HomeArchiveSourceSummary.summaries(from: sampleOperation)
        store.isHealthAvailable = true
        store.isHealthPushEnabled = true
        store.healthDeliverySummary = HealthIngestDeliverySummary(
            pendingBatchCount: 0,
            pendingSampleCount: 0,
            uploadedBatchCount: 14,
            uploadedSampleCount: 48_210,
            uploadedWorkoutCount: 312,
            uploadedSleepSessionCount: 1_420,
            uploadedElectrocardiogramCount: 6,
            lastUploadedTime: now.addingTimeInterval(-120)
        )
        return store
    }

    public static func sampleHealthBackfillInProgress() -> MobileAppStore {
        let store = sampleConnectedWithHealthUpToDate(scenarioID: "health-backfill")
        store.selectedTab = .healthPush
        store.isHealthSyncRunning = true
        store.healthSyncHeadline = "Reading Heart Rate"
        store.healthSyncDetail = "28 of 188 types · 64,200 records"
        store.healthSyncFraction = 0.42
        return store
    }

    public static func sampleOfflineQueuedOutbox() -> MobileAppStore {
        let store = sampleConnectedWithHealthUpToDate(scenarioID: "offline-outbox")
        store.selectedTab = .healthPush
        store.healthDeliverySummary.pendingBatchCount = 3
        store.healthDeliverySummary.pendingSampleCount = 12_400
        store.healthDeliverySummary.lastUploadFailureMessage = "Mac mini is unreachable right now. Queued batches will upload automatically."
        return store
    }

    // MARK: Private helpers

    private func setHealthWaitingForUnlock(_ waiting: Bool) {
        healthWaitingForUnlock = waiting
        userDefaults.set(waiting, forKey: Self.healthWaitingForUnlockKey)
    }

    private static func tokenAccount(for url: URL) -> String {
        "archive-token:" + RemoteArchiveEndpointConfiguration.originKey(for: url)
    }

    private func savedToken(for url: URL) -> String? {
        credentialStore.readSecret(account: Self.tokenAccount(for: url))
            .flatMap { String(data: $0, encoding: .utf8) }
            .flatMap { $0.isEmpty ? nil : $0 }
    }

    private static func defaultApplicationSupportDirectory() -> URL {
        FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
    }

    private static func defaultCachesDirectory() -> URL {
        FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
    }
}
