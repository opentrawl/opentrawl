import Foundation
import Network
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
    case syncing
    case waitingForUnlock
    case backfillIncomplete
    case queued
    case tokenNeedsIngestPermission(String)
    case collectionChecked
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

    func mobileLogProgress(
        source: MobileIngestSource, writerID: String, historical: Bool
    ) async throws -> Trawl_App_MobileLogProgress {
        throw TrawlClientError.remoteArchiveReadOnly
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
    private static let savedServerAddressKey = OpenTrawlSharedContainer.savedServerAddressKey
    private static let legacySavedServerAddressKey = "ArchiveServerAddress"
    private static let healthEnabledKey = "OpenTrawlHealthPushEnabled"
    private static let healthWaitingForUnlockKey = "OpenTrawlHealthWaitingForUnlock"
    private static let healthHasMoreHistoryKey = "OpenTrawlHealthHasMoreHistory"
    private static let remindersEnabledKey = "OpenTrawlRemindersPushEnabled"
    private static let locationEnabledKey = "OpenTrawlLocationPushEnabled"
    private static let adoptedCloudPairingTimestampKey = "OpenTrawlAdoptedCloudPairingTimestamp"
    nonisolated private static let logger = Logger(subsystem: "org.opentrawl.ios", category: "mobile-store")

    // MARK: Navigation & connection state

    public var selectedTab: MobileAppTab = .homeArchive
    public var pendingPairRequest: HomeArchivePairRequest?
    public var requestedSearchQuery: String?

    public private(set) var serverBaseURL: URL?
    public private(set) var transport: (any RemoteArchiveHomeTransport)?
    public private(set) var connectionRevision: UInt64 = 0
    public private(set) var homeStatus: FederatedTrawlerStatusOperation?
    public private(set) var homeSources: [HomeArchiveSourceSummary] = []
    public private(set) var homeStatusError: String?
    public private(set) var isRefreshingHomeStatus = false

    // MARK: Apple Health push state

    public private(set) var isHealthAvailable = false
    public private(set) var isHealthPushEnabled = false
    public private(set) var isHealthSyncRunning = false
    public private(set) var healthSyncError: String?
    public private(set) var healthWaitingForUnlock = false
    public private(set) var healthHasMoreHistory = false
    public private(set) var healthDeliverySummary = HealthIngestDeliverySummary()

    // MARK: Inbox, Reminders, and Passive Location state

    public private(set) var inboxOutboxSummary = StreamOutboxSummary()
    public private(set) var isRemindersPushEnabled = false
    public private(set) var isRemindersSyncRunning = false
    public private(set) var remindersSyncError: String?
    public private(set) var remindersOutboxSummary = StreamOutboxSummary()

    public private(set) var isLocationTrackingEnabled = false
    public private(set) var locationOutboxSummary = StreamOutboxSummary()
    public private(set) var locationAuthorizationText = "Not requested"

    // MARK: Dependencies

    private let credentialStore: any SecretCredentialStore
    private let userDefaults: UserDefaults
    private let transportFactory: @Sendable (RemoteArchiveEndpointConfiguration) -> any RemoteArchiveHomeTransport
    private let photoCache: RemotePhotoDiskCache
    private let healthOutbox: DurableHealthIngestOutbox?
    private let healthAnchorStore: HealthKitAnchorStore?
    private let inboxOutbox: DurableStreamIngestOutbox
    private let remindersOutbox: DurableStreamIngestOutbox
    private let locationOutbox: DurableStreamIngestOutbox
    private let diagnosticLog: MobileSyncDiagnosticLog
    private let deviceDisplayName: String
    private let isSamplePreviewStore: Bool
    private var didBootstrapPair = false
    private var isAdoptingICloudPairing = false
    private var inboxProvisioning: Task<Void, Never>?
    private var pathMonitor: NWPathMonitor?
    private var lastNetworkPathSatisfied = false
    private var lastTailscaleTunnelUp = false
    private var lastNetworkInterfaces = Set<NWInterface.InterfaceType>()
    private var lastNetworkWasExpensive = false
    public private(set) var mobileLogProgress: [MobileIngestSource: Trawl_App_MobileLogProgress] = [:]
    private var progressTask: Task<Void, Never>?
    private var healthCollectionRequested = false
    private var activeHealthSyncBudget: Duration?
    private var pendingHealthSyncBudget: Duration??
    private var pendingHealthReconcileFullDailyHistory = false
    private var historyPausedForUpload = false
    private var healthObserverCompletions: [() -> Void] = []

    #if canImport(HealthKit)
    private let healthStore: HKHealthStore?
    private var observingHealthKit = false
    #endif
    #if canImport(EventKit) && os(iOS)
    private var remindersCollector: RemindersExportCollector?
    #endif
    #if canImport(CoreLocation) && os(iOS)
    private var locationCollector: LocationExportCollector?
    #endif
    #if canImport(MetricKit) && os(iOS)
    private var passiveEnergyObserver: PassiveEnergyTelemetryObserver?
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
        let outboxDirectory = resolvedStorage.appendingPathComponent("opentrawl-mobile-outbox", isDirectory: true)
        self.photoCache = RemotePhotoDiskCache(
            cacheDirectoryURL: resolvedCache.appendingPathComponent("opentrawl-remote-photos", isDirectory: true)
        )
        self.diagnosticLog = MobileSyncDiagnosticLog(baseDirectoryURL: outboxDirectory)
        self.healthOutbox = try? DurableHealthIngestOutbox(baseDirectoryURL: outboxDirectory)
        self.healthAnchorStore = try? HealthKitAnchorStore(baseDirectoryURL: outboxDirectory)
        if isSamplePreviewStore {
            self.inboxOutbox = DurableStreamIngestOutbox(
                source: .inbox,
                rootDirectory: outboxDirectory.appendingPathComponent("inbox", isDirectory: true),
                diagnosticLog: diagnosticLog
            )
            self.remindersOutbox = DurableStreamIngestOutbox(
                source: .reminders,
                rootDirectory: outboxDirectory.appendingPathComponent("reminders", isDirectory: true),
                diagnosticLog: diagnosticLog
            )
            self.locationOutbox = DurableStreamIngestOutbox(
                source: .location,
                rootDirectory: outboxDirectory.appendingPathComponent("location", isDirectory: true),
                diagnosticLog: diagnosticLog
            )
        } else {
            self.inboxOutbox = DurableStreamIngestOutbox(source: .inbox, diagnosticLog: diagnosticLog)
            self.remindersOutbox = DurableStreamIngestOutbox(source: .reminders, diagnosticLog: diagnosticLog)
            self.locationOutbox = DurableStreamIngestOutbox(source: .location, diagnosticLog: diagnosticLog)
        }

        #if canImport(HealthKit)
        let healthAvailable = HKHealthStore.isHealthDataAvailable()
        self.isHealthAvailable = healthAvailable
        self.healthStore = healthAvailable ? HKHealthStore() : nil
        #else
        self.isHealthAvailable = false
        #endif

        self.isHealthPushEnabled = userDefaults.bool(forKey: Self.healthEnabledKey)
        self.healthWaitingForUnlock = userDefaults.bool(forKey: Self.healthWaitingForUnlockKey)
        self.healthHasMoreHistory = userDefaults.bool(forKey: Self.healthHasMoreHistoryKey)
        self.isRemindersPushEnabled = userDefaults.bool(forKey: Self.remindersEnabledKey)
        self.isLocationTrackingEnabled = userDefaults.bool(forKey: Self.locationEnabledKey)

        let savedAddress = userDefaults.string(forKey: Self.savedServerAddressKey)
            ?? userDefaults.string(forKey: Self.legacySavedServerAddressKey)
        if let savedAddress,
           let url = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: savedAddress) {
            userDefaults.set(url.absoluteString, forKey: Self.savedServerAddressKey)
            if !isSamplePreviewStore, let keychain = credentialStore as? KeychainSecretCredentialStore {
                keychain.retireLocalMirror(account: OpenTrawlSharedContainer.tokenAccount(for: url))
            }
            self.serverBaseURL = url
            if let token = savedToken(for: url) {
                self.transport = transportFactory(
                    RemoteArchiveEndpointConfiguration(serverBaseURL: url, bearerToken: token)
                )
            }
        }

        #if canImport(EventKit) && os(iOS)
        if !isSamplePreviewStore {
            self.remindersCollector = RemindersExportCollector(defaults: userDefaults)
        }
        #endif
        #if canImport(CoreLocation) && os(iOS)
        if !isSamplePreviewStore {
            let collector = LocationExportCollector(
                outbox: self.locationOutbox,
                deviceName: deviceDisplayName,
                diagnosticLog: diagnosticLog,
                onUploadDue: { [weak self] in
                    guard let self else { return }
                    Task { await self.flushPendingLocationBatches() }
                }
            )
            collector.onAuthorizationChanged = { [weak self] summary in
                self?.updateLocationAuthorizationLabel(summary)
            }
            self.locationCollector = collector
            self.updateLocationAuthorizationLabel(collector.authorizationSummary)
            if self.isLocationTrackingEnabled {
                collector.configure(enabled: true)
            }
        }
        #endif
        #if canImport(MetricKit) && os(iOS)
        if !isSamplePreviewStore {
            let observer = PassiveEnergyTelemetryObserver(
                baseDirectoryURL: outboxDirectory,
                diagnosticLog: diagnosticLog
            )
            observer.start()
            self.passiveEnergyObserver = observer
        }
        #endif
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
        guard isHealthPushEnabled else { return .notEnabled }
        if healthDeliverySummary.tokenRejectedForIngest {
            return .tokenNeedsIngestPermission(
                healthDeliverySummary.lastUploadFailureMessage
                    ?? "Create a pairing token with --ingest=all on your Mac."
            )
        }
        if !isConnectedToHome {
            return .needsHomeConnection
        }
        if let error = healthSyncError { return .failed(error) }
        if healthWaitingForUnlock { return .waitingForUnlock }
        if isHealthSyncRunning { return .syncing }
        if healthHasMoreHistory { return .backfillIncomplete }
        if healthDeliverySummary.pendingBatchCount > 0 { return .queued }
        if let message = healthDeliverySummary.lastUploadFailureMessage { return .failed(message) }
        return .collectionChecked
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

    /// Automatically adopts pairing credentials published by the user's own
    /// OpenTrawl Mac archive into Apple's end-to-end encrypted iCloud Keychain,
    /// mirroring Agent Keyring's zero-touch Mac-to-iPhone pairing flow.
    public func adoptICloudPairingIfAvailable(forceRefresh: Bool = false) async {
        guard !isSamplePreviewStore, !isAdoptingICloudPairing else { return }
        isAdoptingICloudPairing = true
        defer { isAdoptingICloudPairing = false }

        guard let cloudRecord = ICloudPairingStore().read(),
              let cloudURL = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: cloudRecord.serverBaseURLString),
              RemoteArchiveEndpointConfiguration.usesEncryptedOrLoopbackTransport(for: cloudURL),
              !cloudRecord.bearerToken.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            return
        }
        let lastAdoptedTimestamp = Int64(userDefaults.integer(forKey: Self.adoptedCloudPairingTimestampKey))
        let needsAdoption = forceRefresh
            || !isConnectedToHome
            || healthDeliverySummary.tokenRejectedForIngest
            || cloudRecord.updatedAtUnixSeconds > lastAdoptedTimestamp
            || serverBaseURL?.absoluteString != cloudURL.absoluteString
        guard needsAdoption else { return }

        await diagnosticLog.record(category: "pair", message: "adopting iCloud Keychain pairing for host=\(cloudRecord.hostDisplayName)")
        do {
            try await connectHome(address: cloudURL.absoluteString, token: cloudRecord.bearerToken)
            userDefaults.set(Int(cloudRecord.updatedAtUnixSeconds), forKey: Self.adoptedCloudPairingTimestampKey)
            await diagnosticLog.record(category: "pair", message: "iCloud Keychain pairing succeeded")
        } catch {
            switch error {
            case TrawlClientError.remoteServerUnreachable, TrawlClientError.timedOut, is URLError:
                let candidate = transportFactory(
                    RemoteArchiveEndpointConfiguration(serverBaseURL: cloudURL, bearerToken: cloudRecord.bearerToken)
                )
                do {
                    try await savePairing(candidate)
                    userDefaults.set(Int(cloudRecord.updatedAtUnixSeconds), forKey: Self.adoptedCloudPairingTimestampKey)
                    await diagnosticLog.record(category: "pair", message: "saved iCloud Keychain pairing offline")
                    await ensureInboxUploadAccess()
                } catch {
                    await diagnosticLog.record(category: "pair", message: "could not save offline pairing")
                }
            default:
                await diagnosticLog.record(category: "pair", message: "iCloud Keychain pairing rejected")
            }
        }
    }

    /// Pairs automatically when launched by a paired developer Mac with
    /// `OPENTRAWL_BOOTSTRAP_PAIR_URL` in the process environment. Third-party
    /// apps and websites cannot set process environment variables on iOS.
    public func bootstrapPairFromEnvironmentIfPresent() async {
        guard !didBootstrapPair else { return }
        didBootstrapPair = true
        guard let rawURL = ProcessInfo.processInfo.environment["OPENTRAWL_BOOTSTRAP_PAIR_URL"],
              !rawURL.isEmpty,
              let url = URL(string: rawURL),
              let request = HomeArchivePairRequest(url: url),
              !request.bearerToken.isEmpty else {
            return
        }
        await diagnosticLog.record(category: "pair", message: "bootstrap pairing requested for host=\(request.serverAddress)")
        do {
            try await connectHome(address: request.serverAddress, token: request.bearerToken)
            await diagnosticLog.record(category: "pair", message: "bootstrap pairing succeeded")
        } catch {
            homeStatusError = error.localizedDescription
            await diagnosticLog.record(category: "pair", message: "bootstrap pairing failed: \(error.localizedDescription)")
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
        try await savePairing(candidate)
        homeStatus = freshStatus
        homeSources = HomeArchiveSourceSummary.summaries(from: freshStatus)
        homeStatusError = nil

        await healthOutbox?.clearFailureState()
        await inboxOutbox.clearFailureState()
        await remindersOutbox.clearFailureState()
        await locationOutbox.clearFailureState()
        await flushAllPendingOutboxes()
        await ensureInboxUploadAccess()
    }

    private func savePairing(_ candidate: any RemoteArchiveHomeTransport) async throws {
        let endpoint = candidate.endpointConfiguration
        let url = endpoint.serverBaseURL
        let account = OpenTrawlSharedContainer.tokenAccount(for: url)
        if transport?.endpointConfiguration != endpoint { stopDelivery() }
        guard credentialStore.writeSecret(Data(endpoint.bearerToken.utf8), account: account) == errSecSuccess else {
            throw TrawlClientError.remoteAuthenticationRequired
        }
        let previous = serverBaseURL
        userDefaults.set(url.absoluteString, forKey: Self.savedServerAddressKey)
        serverBaseURL = url
        transport = candidate
        connectionRevision &+= 1
        if let previous, OpenTrawlSharedContainer.tokenAccount(for: previous) != account {
            credentialStore.deleteSecret(account: OpenTrawlSharedContainer.tokenAccount(for: previous))
            await photoCache.clearAll()
        }
    }

    /// The API replaces the previous secret on issue. Concurrent foreground
    /// and background launches must share one request for this writer.
    public func ensureInboxUploadAccess() async {
        guard !isSamplePreviewStore, let client = transport as? HTTPTrawlClient else { return }
        if let inboxProvisioning { await inboxProvisioning.value; return }
        let work = Task {
            let archive = client.configuration.serverBaseURL
            do {
                let writerID = try await inboxOutbox.writerID(boundTo: archive)
                try Task.checkCancellation()
                if let saved = InboxUploadCredential.load(),
                   saved.archive == archive, saved.writerID == writerID, !saved.token.isEmpty { return }
                let token = try await client.issueIngestToken(source: .inbox, writerID: writerID)
                try Task.checkCancellation()
                try InboxUploadCredential(archive: archive, writerID: writerID, token: token).save()
                await diagnosticLog.record(category: "pair", message: "Inbox upload access ready")
            } catch {
                guard !Task.isCancelled else { return }
                let reason: String
                switch error {
                case TrawlClientError.remoteAccessDenied, TrawlClientError.remoteAuthenticationRequired:
                    reason = "permission denied"
                case TrawlClientError.remoteServerUnreachable, TrawlClientError.timedOut,
                     TrawlClientError.remoteInsecureTransportRejected, is URLError:
                    reason = "archive unreachable"
                case TrawlClientError.remoteRequestRejected, TrawlClientError.remoteEndpointUnsupported:
                    reason = "archive rejected request"
                default:
                    reason = "could not prepare or save access"
                }
                await diagnosticLog.record(category: "pair", message: "Inbox upload access deferred: \(reason)")
            }
        }
        inboxProvisioning = work
        await work.value
        if !work.isCancelled { inboxProvisioning = nil }
    }

    private func stopDelivery() {
        inboxProvisioning?.cancel()
        inboxProvisioning = nil
        if !isSamplePreviewStore { InboxUploadCredential.clear() }
        progressTask?.cancel()
        progressTask = nil
        mobileLogProgress.removeAll()
        MobileLogUploads.cancel()
    }

    public func forgetHome() {
        stopDelivery()
        if let serverBaseURL {
            credentialStore.deleteSecret(account: OpenTrawlSharedContainer.tokenAccount(for: serverBaseURL))
        }
        userDefaults.removeObject(forKey: Self.savedServerAddressKey)
        userDefaults.removeObject(forKey: Self.legacySavedServerAddressKey)
        serverBaseURL = nil
        transport = nil
        connectionRevision &+= 1
        homeStatus = nil
        homeSources = []
        homeStatusError = nil
        let cache = photoCache
        Task { await cache.clearAll() }
    }

    public func refreshHomeStatus() async {
        await refreshOutboxSummary()
        guard let transport, !isRefreshingHomeStatus else { return }
        let revision = connectionRevision
        isRefreshingHomeStatus = true
        defer { isRefreshingHomeStatus = false }
        do {
            let fresh = try await transport.status()
            guard revision == connectionRevision else { return }
            homeStatus = fresh
            homeSources = HomeArchiveSourceSummary.summaries(from: fresh)
            homeStatusError = nil
            await ensureInboxUploadAccess()
        } catch TrawlClientError.cancelled {
            return
        } catch TrawlClientError.remoteAuthenticationRequired {
            homeStatusError = TrawlClientError.remoteAuthenticationRequired.localizedDescription
            isRefreshingHomeStatus = false
            await adoptICloudPairingIfAvailable(forceRefresh: true)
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
        guard !isSamplePreviewStore else { return }
        if let healthOutbox {
            healthDeliverySummary = await healthOutbox.currentSummary()
        }
        inboxOutboxSummary = await inboxOutbox.summary()
        remindersOutboxSummary = await remindersOutbox.summary()
        locationOutboxSummary = await locationOutbox.summary()
    }

    // While visible, follow the last phone receipt through the Mac's import
    // and index commits. No timers run in the background or when caught up.
    public func followMobileLogProgress() {
        guard !isSamplePreviewStore, !MobileLogUploads.isInBackground, let transport,
              progressTask == nil else { return }
        let revision = connectionRevision
        progressTask = Task { [weak self] in
            defer {
                if !Task.isCancelled { self?.progressTask = nil }
            }
            var delay = 1
            while let self, !Task.isCancelled, !MobileLogUploads.isInBackground, revision == self.connectionRevision {
                let previous = self.mobileLogProgress
                var latest: [MobileIngestSource: Trawl_App_MobileLogProgress] = [:]
                for (source, outbox) in [(MobileIngestSource.inbox, self.inboxOutbox),
                                         (.location, self.locationOutbox), (.reminders, self.remindersOutbox)] {
                    if let progress = try? await outbox.logProgress(using: transport), progress.received > 0 {
                        latest[source] = progress
                    }
                }
                if let progress = try? await self.healthOutbox?.logProgress(using: transport), progress.received > 0 {
                    latest[.health] = progress
                }
                guard !Task.isCancelled, revision == self.connectionRevision else { return }
                self.mobileLogProgress = latest
                let indexedNewRecords = latest.contains { (previous[$0.key]?.indexed ?? 0) < $0.value.indexed }
                if indexedNewRecords { await self.refreshHomeStatus() }
                let awaitingIndex = latest.contains { $0.value.indexed < $0.value.received }
                let awaitingReceipt = self.inboxOutboxSummary.uploadedBatchCount > Int(latest[.inbox]?.received ?? 0)
                    || self.locationOutboxSummary.uploadedBatchCount > Int(latest[.location]?.received ?? 0)
                    || self.remindersOutboxSummary.uploadedBatchCount > Int(latest[.reminders]?.received ?? 0)
                    || self.healthDeliverySummary.uploadedBatchCount > Int(latest[.health]?.received ?? 0)
                guard awaitingIndex || awaitingReceipt else { break }
                try? await Task.sleep(for: .seconds(delay))
                delay = min(delay * 2, 30)
            }
        }
    }

    public func pauseMobileLogProgress() {
        progressTask?.cancel()
        progressTask = nil
    }

    public func mobileUploadFinished(shareEvent: Bool) async {
        if shareEvent {
            await flushPendingInboxBatches()
            await ensureInboxUploadAccess()
        }
        await refreshOutboxSummary()
        followMobileLogProgress()
        #if canImport(HealthKit)
        resumeHistoryIfReady()
        #endif
    }

    #if canImport(HealthKit)
    private func resumeHistoryIfReady() {
        guard historyPausedForUpload, !isHealthSyncRunning, !healthWaitingForUnlock,
              !MobileLogUploads.isInBackground,
              healthDeliverySummary.pendingBatchCount < HealthKitExportCollector.resumeHistoryBelowPendingBatchCount else { return }
        historyPausedForUpload = false
        Task { await self.syncHealthToHome(timeBudget: .seconds(30)) }
    }
    #endif

    public func flushAllPendingOutboxes() async {
        MobileLogUploads.resumeDeferredUploads()
        await flushPendingInboxBatches()
        await flushPendingRemindersBatches()
        await flushPendingLocationBatches()
        await flushPendingHealthBatches()
    }

    public func flushPendingInboxBatches() async {
        guard let transport else {
            inboxOutboxSummary = await inboxOutbox.summary()
            return
        }
        inboxOutboxSummary = await inboxOutbox.drain(using: transport)
    }

    public func submitQuickInboxNote(title: String, body: String) async throws -> InboxDropSubmissionResult {
        let draft = PendingInboxDropDraft(
            title: title,
            userNote: "",
            sourceApplicationName: "OpenTrawl",
            originalFilename: "",
            mimeType: "text/plain",
            sourceURLString: "",
            plainText: body
        )
        let result = try await InboxDropSubmissionService.submit(
            drafts: [draft],
            deviceName: deviceDisplayName,
            outbox: inboxOutbox,
            credentialStore: credentialStore
        )
        inboxOutboxSummary = await inboxOutbox.summary()
        return result
    }

    public func enableRemindersPushAndSync() async {
        #if canImport(EventKit) && os(iOS)
        guard let remindersCollector else { return }
        remindersSyncError = nil
        do {
            let granted = try await remindersCollector.requestAuthorization()
            guard granted else {
                remindersSyncError = "Allow full access to Reminders in iOS Settings to sync."
                return
            }
            userDefaults.set(true, forKey: Self.remindersEnabledKey)
            isRemindersPushEnabled = true
            await syncRemindersToHome(force: true)
        } catch {
            remindersSyncError = error.localizedDescription
        }
        #endif
    }

    public func syncRemindersToHome(force: Bool = false) async {
        #if canImport(EventKit) && os(iOS)
        guard let remindersCollector, isRemindersPushEnabled, !isRemindersSyncRunning else { return }
        isRemindersSyncRunning = true
        remindersSyncError = nil
        defer { isRemindersSyncRunning = false }
        do {
            if let snapshot = try await remindersCollector.collectSnapshotBatch(
                deviceName: deviceDisplayName,
                force: force
            ) {
                remindersOutboxSummary = try await remindersOutbox.enqueue(
                    snapshot.batch,
                    batchIdentifier: snapshot.batch.clientBatchIdentifier,
                    itemCount: snapshot.itemCount
                )
                remindersCollector.commitSnapshotState(snapshot)
            }
            await flushPendingRemindersBatches()
        } catch {
            remindersSyncError = error.localizedDescription
            await diagnosticLog.record(category: "reminders", message: "sync failed: \(error.localizedDescription)")
        }
        #endif
    }

    public func flushPendingRemindersBatches() async {
        guard let transport else {
            remindersOutboxSummary = await remindersOutbox.summary()
            return
        }
        remindersOutboxSummary = await remindersOutbox.drain(using: transport)
    }

    public func setLocationTrackingEnabled(_ enabled: Bool) {
        isLocationTrackingEnabled = enabled
        userDefaults.set(enabled, forKey: Self.locationEnabledKey)
        #if canImport(CoreLocation) && os(iOS)
        locationCollector?.configure(enabled: enabled)
        if let summary = locationCollector?.authorizationSummary {
            updateLocationAuthorizationLabel(summary)
        }
        #endif
    }

    public func resumeLocationTracking() {
        #if canImport(CoreLocation) && os(iOS)
        if isLocationTrackingEnabled { locationCollector?.handleApplicationDidBecomeActive() }
        #endif
    }

    public func recordDiagnostic(category: String, message: String) {
        guard !isSamplePreviewStore else { return }
        let log = diagnosticLog
        Task { await log.record(category: category, message: message) }
    }

    public func flushPendingLocationBatches() async {
        guard let transport else {
            locationOutboxSummary = await locationOutbox.summary()
            return
        }
        locationOutboxSummary = await locationOutbox.drain(using: transport)
    }

    #if canImport(CoreLocation) && os(iOS)
    private func updateLocationAuthorizationLabel(_ summary: LocationAuthorizationSummary) {
        switch summary {
        case .notDetermined:
            locationAuthorizationText = "Not requested"
        case .deniedOrRestricted:
            locationAuthorizationText = "Denied in iOS Settings"
        case .whenInUseOnly:
            locationAuthorizationText = "While Using"
        case .always:
            locationAuthorizationText = "Always"
        }
    }
    #endif

    public func flushPendingHealthBatches() async {
        guard let healthOutbox, let transport else {
            await refreshOutboxSummary()
            return
        }
        if !isHealthSyncRunning {
            try? await healthOutbox.markReadyForUpload()
        }
        healthDeliverySummary = await healthOutbox.drain(using: transport)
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

    private static func isWiderHealthSyncBudget(_ requested: Duration?, than current: Duration?) -> Bool {
        guard let current else { return false }
        guard let requested else { return true }
        return requested > current
    }

    public func syncHealthToHome(
        timeBudget: Duration? = nil,
        reconcileFullDailyHistory: Bool = false
    ) async {
        #if canImport(HealthKit)
        guard let healthStore, let healthOutbox, let healthAnchorStore else {
            healthSyncError = "Apple Health storage is unavailable."
            return
        }
        guard isHealthPushEnabled else { return }
        if isHealthSyncRunning {
            if reconcileFullDailyHistory || Self.isWiderHealthSyncBudget(timeBudget, than: activeHealthSyncBudget) {
                healthCollectionRequested = true
                pendingHealthReconcileFullDailyHistory = pendingHealthReconcileFullDailyHistory || reconcileFullDailyHistory
                if let queued = pendingHealthSyncBudget {
                    if Self.isWiderHealthSyncBudget(timeBudget, than: queued) {
                        pendingHealthSyncBudget = .some(timeBudget)
                    }
                } else {
                    pendingHealthSyncBudget = .some(timeBudget)
                }
            }
            return
        }

        isHealthSyncRunning = true
        activeHealthSyncBudget = timeBudget
        historyPausedForUpload = false
        healthSyncError = nil
        setHealthWaitingForUnlock(false)
        defer {
            isHealthSyncRunning = false
            activeHealthSyncBudget = nil
            if healthCollectionRequested {
                healthCollectionRequested = false
                let nextBudget = pendingHealthSyncBudget
                let nextReconcile = pendingHealthReconcileFullDailyHistory
                pendingHealthSyncBudget = nil
                pendingHealthReconcileFullDailyHistory = false
                Task {
                    await self.processHealthChanges(
                        requestedBudget: nextBudget,
                        reconcileFullDailyHistory: nextReconcile
                    )
                }
            } else {
                resumeHistoryIfReady()
            }
        }

        let collector = HealthKitExportCollector(healthStore: healthStore, deviceName: deviceDisplayName)
        do {
            let passResult = try await collector.collectDeltasIntoOutbox(
                anchorStore: healthAnchorStore,
                outbox: healthOutbox,
                diagnosticLog: diagnosticLog,
                timeBudget: timeBudget,
                reconcileFullDailyHistory: reconcileFullDailyHistory,
                onDrainCheckpoint: { [weak self] in
                    Task { @MainActor [weak self] in await self?.flushPendingHealthBatches() }
                }
            )
            historyPausedForUpload = passResult.historyPausedForUpload
            setHealthWaitingForUnlock(passResult.waitingForDeviceUnlock)
            setHealthHasMoreHistory(passResult.moreHistoryRemaining)
            await flushPendingHealthBatches()
            followMobileLogProgress()
        } catch is CancellationError {
            await diagnosticLog.record(category: "health", message: "sync cancelled")
            await refreshOutboxSummary()
        } catch {
            healthSyncError = error.localizedDescription
            await diagnosticLog.record(category: "health", message: "sync failed: \(error.localizedDescription)")
            Self.logger.error("health push sync failed: \(error.localizedDescription, privacy: .public)")
        }
        #endif
    }

    public func resetHealthSyncAndBackfill() async {
        setHealthHasMoreHistory(true)
        try? await healthAnchorStore?.resetAllAnchors()
        await syncHealthToHome(reconcileFullDailyHistory: true)
    }

    // Coalesce notifications arriving during a read into one subsequent pass.
    // HealthKit completion refers to collection, independent of network delivery.
    private func processHealthChanges(
        requestedBudget: Duration?? = nil,
        reconcileFullDailyHistory: Bool = false
    ) async {
        if isHealthSyncRunning {
            healthCollectionRequested = true
            pendingHealthReconcileFullDailyHistory = pendingHealthReconcileFullDailyHistory || reconcileFullDailyHistory
            if let requestedBudget {
                if let queued = pendingHealthSyncBudget {
                    if Self.isWiderHealthSyncBudget(requestedBudget, than: queued) {
                        pendingHealthSyncBudget = .some(requestedBudget)
                    }
                } else {
                    pendingHealthSyncBudget = .some(requestedBudget)
                }
            }
            return
        }
        let completions = healthObserverCompletions
        healthObserverCompletions.removeAll()
        let defaultBudget: Duration = MobileLogUploads.isInBackground ? .seconds(20) : .seconds(30)
        let effectiveBudget: Duration?
        if let requestedBudget {
            effectiveBudget = requestedBudget
        } else {
            effectiveBudget = defaultBudget
        }
        await syncHealthToHome(
            timeBudget: effectiveBudget,
            reconcileFullDailyHistory: reconcileFullDailyHistory
        )
        for completion in completions { completion() }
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
                    guard let self else { completion(); return }
                    self.healthObserverCompletions.append(completion)
                    await self.processHealthChanges()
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

    /// Retry on a connection or VPN transition. A satisfied path alone does
    /// not indicate whether the archive Mac can accept uploads.
    public func startConnectivityMonitor() {
        guard !isSamplePreviewStore, pathMonitor == nil else { return }
        let monitor = NWPathMonitor()
        monitor.pathUpdateHandler = { [weak self] path in
            let isSatisfied = path.status == .satisfied
            let isTailscaleUp = HTTPTrawlClient.hasActiveTailscaleTunnel()
            let interfaces = Set(path.availableInterfaces.map(\.type).filter { path.usesInterfaceType($0) })
            Task { @MainActor [weak self] in
                guard let self else { return }
                // A VPN can keep the same tunnel interface across a cellular/Wi-Fi handoff.
                let changedInterfaces = interfaces != self.lastNetworkInterfaces || path.isExpensive != self.lastNetworkWasExpensive
                self.lastNetworkInterfaces = interfaces
                self.lastNetworkWasExpensive = path.isExpensive
                let wasSatisfied = self.lastNetworkPathSatisfied
                let wasTailscaleUp = self.lastTailscaleTunnelUp
                self.lastNetworkPathSatisfied = isSatisfied
                self.lastTailscaleTunnelUp = isTailscaleUp
                guard isSatisfied, self.isConnectedToHome else { return }
                guard !wasSatisfied || changedInterfaces || (!wasTailscaleUp && isTailscaleUp) else { return }
                self.followMobileLogProgress()
                Task { await self.ensureInboxUploadAccess() }
                await self.flushAllPendingOutboxes()
            }
        }
        monitor.start(queue: DispatchQueue(label: "org.opentrawl.ios.path-monitor", qos: .utility))
        pathMonitor = monitor
    }

    public func handleProtectedDataDidBecomeAvailable() {
        Task { await self.ensureInboxUploadAccess() }
        guard healthWaitingForUnlock, isHealthPushEnabled else { return }
        setHealthWaitingForUnlock(false)
        Task { await processHealthChanges() }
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

    private func setHealthHasMoreHistory(_ hasMore: Bool) {
        healthHasMoreHistory = hasMore
        userDefaults.set(hasMore, forKey: Self.healthHasMoreHistoryKey)
    }

    private func savedToken(for url: URL) -> String? {
        credentialStore.readSecret(account: OpenTrawlSharedContainer.tokenAccount(for: url))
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
