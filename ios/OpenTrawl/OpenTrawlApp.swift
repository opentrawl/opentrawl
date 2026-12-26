import BackgroundTasks
import OpenTrawlMobileCore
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
                Task { @MainActor in
                    await delegate.store.flushLocationBufferNow()
                    await delegate.store.flushAllPendingOutboxes()
                }
                MobileBackgroundSyncScheduler.schedule()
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
        MobileLogUploads.onChange = { [weak self] shareEvent in
            await self?.store.mobileUploadFinished(shareEvent: shareEvent)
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

    @MainActor
    static func register(store: MobileAppStore) {
        BGTaskScheduler.shared.register(forTaskWithIdentifier: identifier, using: nil) { task in
            nonisolated(unsafe) let task = task
            Task { @MainActor in
                schedule()
                let syncWork = Task { @MainActor in
                    await store.flushAllPendingOutboxes()
                    await store.ensureInboxUploadAccess()
                    if store.isRemindersPushEnabled {
                        await store.syncRemindersToHome()
                    }
                    if UIApplication.shared.isProtectedDataAvailable, store.isHealthPushEnabled {
                        await store.syncHealthToHome(timeBudget: .seconds(45))
                    }
                }
                task.expirationHandler = { syncWork.cancel() }
                await syncWork.value
                task.setTaskCompleted(success: !syncWork.isCancelled)
            }
        }
    }

    static func schedule() {
        let request = BGProcessingTaskRequest(identifier: identifier)
        request.requiresNetworkConnectivity = false
        request.requiresExternalPower = false
        request.earliestBeginDate = Date().addingTimeInterval(3600)
        if #available(iOS 27, *) {
            BGTaskScheduler.shared.submitTaskRequest(request) { _ in }
        } else {
            try? BGTaskScheduler.shared.submit(request)
        }
    }
}
