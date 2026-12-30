import BackgroundTasks
import OpenTrawlMobileCore
import OSLog
import SwiftUI
import UIKit

@main
struct OpenTrawlApp: App {
    @UIApplicationDelegateAdaptor private var delegate: AppDelegate
    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            OpenTrawlRootView(store: delegate.store)
                .onOpenURL { url in delegate.store.handleDeepLink(url) }
        }
        .onChange(of: scenePhase) { _, phase in
            switch phase {
            case .active:
                MobileLogUploads.isInBackground = false
                delegate.store.resumeLocationTracking()
                Task { await delegate.store.syncHealthToHome(timeBudget: .seconds(30)) }
                Task {
                    await delegate.store.bootstrapPairFromEnvironmentIfPresent()
                    await delegate.store.adoptICloudPairingIfAvailable()
                    await delegate.store.flushAllPendingOutboxes()
                    delegate.store.followMobileLogProgress()
                    await delegate.store.refreshHomeStatus()
                    if delegate.store.isRemindersPushEnabled {
                        await delegate.store.syncRemindersToHome()
                    }
                }
            case .background:
                MobileLogUploads.isInBackground = true
                delegate.store.pauseMobileLogProgress()
                Task { await delegate.store.flushAllPendingOutboxes() }
                Task { await MobileBackgroundSyncScheduler.schedule() }
            default:
                break
            }
        }
    }
}

/// Root SwiftUI shell taking an injected `MobileAppStore` so Stebe scenarios can
/// mount every state deterministically with zero view wrappers.
struct OpenTrawlRootView: View {
    @Bindable var store: MobileAppStore

    var body: some View {
        TabView(selection: $store.selectedTab) {
            ArchiveTab(store: store)
                .tabItem {
                    Label(store.homeTabTitle, systemImage: "macmini")
                }
                .tag(MobileAppTab.homeArchive)

            HealthPushView(store: store)
                .tabItem {
                    Label("Sync", systemImage: "arrow.triangle.2.circlepath.circle")
                }
                .tag(MobileAppTab.healthPush)
        }
        .tint(TrawlDesign.Colors.selectBlue)
        .task {
            await store.bootstrapPairFromEnvironmentIfPresent()
            await store.adoptICloudPairingIfAvailable()
            await store.refreshOutboxSummary()
        }
    }
}

@MainActor
final class AppDelegate: NSObject, UIApplicationDelegate {
    let store = MobileAppStore(deviceDisplayName: UIDevice.current.name)
    private var unlockObserver: NSObjectProtocol?

    func application(
        _ application: UIApplication,
        didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil
    ) -> Bool {
        MobileLogUploads.beginUploadTime = { expire in
            var identifier = UIBackgroundTaskIdentifier.invalid
            let end: @MainActor () -> Void = {
                guard identifier != .invalid else { return }
                application.endBackgroundTask(identifier)
                identifier = .invalid
            }
            identifier = application.beginBackgroundTask(withName: "Archive upload") {
                guard identifier != .invalid else { return }
                expire()
                end()
            }
            guard identifier != .invalid else { return nil }
            if application.applicationState == .background, application.backgroundTimeRemaining < 6 {
                end()
                return nil
            }
            return end
        }
        MobileLogUploads.onChange = { [weak self] shareEvent in
            await self?.store.mobileUploadFinished(shareEvent: shareEvent)
        }
        MobileLogUploads.onDiagnostic = { [weak self] category, message in
            self?.store.recordDiagnostic(category: category, message: message)
        }
        Task { await store.ensureInboxUploadAccess() }
        MobileBackgroundSyncScheduler.register(store: store)
        store.startHealthKitBackgroundObservers()
        store.startConnectivityMonitor()
        unlockObserver = NotificationCenter.default.addObserver(
            forName: UIApplication.protectedDataDidBecomeAvailableNotification,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            MainActor.assumeIsolated {
                self?.store.handleProtectedDataDidBecomeAvailable()
            }
        }
        return true
    }

    func application(
        _ application: UIApplication,
        handleEventsForBackgroundURLSession identifier: String,
        completionHandler: @escaping () -> Void
    ) {
        MobileLogUploads.handleEvents(for: identifier, completionHandler: completionHandler)
    }
}

enum MobileBackgroundSyncScheduler {
    static let identifier = "org.opentrawl.ios.sync"
    static let logger = Logger(subsystem: "org.opentrawl.ios", category: "background-sync")

    @MainActor
    static func register(store: MobileAppStore) {
        register(identifier: MobileLogUploads.retryIdentifier) {
            await store.flushAllPendingOutboxes()
            await store.ensureInboxUploadAccess()
        }
        register(identifier: identifier) {
            await schedule()
            await store.flushAllPendingOutboxes()
            await store.ensureInboxUploadAccess()
            if !Task.isCancelled, store.isRemindersPushEnabled {
                await store.syncRemindersToHome()
            }
            if !Task.isCancelled, UIApplication.shared.isProtectedDataAvailable, store.isHealthPushEnabled {
                await store.syncHealthToHome(timeBudget: .seconds(45))
            }
        }
    }

    private static func register(identifier: String, work: @escaping @MainActor @Sendable () async -> Void) {
        let registered = BGTaskScheduler.shared.register(forTaskWithIdentifier: identifier, using: nil) { task in
            let syncWork = Task {
                await MobileLogUploads.$requiresSystemTransfer.withValue(true) { await work() }
            }
            task.expirationHandler = { syncWork.cancel() }
            nonisolated(unsafe) let task = task
            Task {
                await syncWork.value
                task.setTaskCompleted(success: !syncWork.isCancelled)
            }
        }
        if !registered {
            logger.error("Could not register background task \(identifier, privacy: .public)")
        }
    }

    static func schedule() async {
        let request = BGProcessingTaskRequest(identifier: identifier)
        request.requiresNetworkConnectivity = false
        request.requiresExternalPower = false
        request.earliestBeginDate = Date().addingTimeInterval(3600)
        do {
            if #available(iOS 27, *) {
                try await BGTaskScheduler.shared.submitTaskRequest(request)
            } else {
                try BGTaskScheduler.shared.submit(request)
            }
        } catch {
            logger.error("Could not schedule periodic sync: \(error)")
        }
    }
}
