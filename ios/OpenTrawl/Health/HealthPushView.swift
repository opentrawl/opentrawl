import BackgroundTasks
import OpenTrawlMobileCore
import TrawlClient
import SwiftUI
import UIKit

/// Controls Apple Health collection into the local durable protobuf outbox and
/// live delivery to the connected OpenTrawl archive Mac.
struct HealthPushView: View {
    let store: MobileAppStore
    @State private var confirmFullBackfill = false

    var body: some View {
        NavigationStack {
            List {
                destinationSection
                statusSection
                countsSection
                actionsSection
                inboxSection
                remindersSection
                locationSection
            }
            .listStyle(.insetGrouped)
            .navigationTitle("iPhone Sync")
            .task {
                store.followMobileLogProgress()
                await store.refreshHomeStatus()
            }
            .refreshable {
                await store.refreshOutboxSummary()
                await store.flushAllPendingOutboxes()
                store.followMobileLogProgress()
                await store.refreshHomeStatus()
                if store.isRemindersPushEnabled {
                    await store.syncRemindersToHome(force: true)
                }
                if store.isHealthPushEnabled {
                    await store.syncHealthToHome()
                }
            }
            .alert(
                "Re-read all Apple Health history?",
                isPresented: $confirmFullBackfill
            ) {
                Button("Start Full Backfill") {
                    Task { await runInteractiveBackfill(resetAnchors: true) }
                }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("Reads every allowed Apple Health type from the start and pushes deduplicated batches to \(store.homeHostName). Existing records on your Mac are not duplicated.")
            }
        }
    }

    private var destinationSection: some View {
        Section {
            HStack(alignment: .top, spacing: 12) {
                Image(systemName: "heart.fill")
                    .font(.title2)
                    .foregroundStyle(TrawlDesign.Colors.matchRed)
                    .frame(width: 30)
                VStack(alignment: .leading, spacing: 4) {
                    HStack(spacing: 6) {
                        Text("Apple Health").font(.headline)
                        TrawlBadge(
                            text: store.isConnectedToHome ? "→ \(store.homeHostName)" : "Not paired",
                            tint: store.isConnectedToHome ? TrawlDesign.Colors.selectBlue : TrawlDesign.Colors.warningAmber
                        )
                    }
                    Text("Workouts, sleep, ECGs, activity rings and other permitted readings go directly to \(store.isConnectedToHome ? store.homeHostName : "your archive Mac").")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
            .padding(.vertical, 4)
        }
    }

    @ViewBuilder
    private var statusSection: some View {
        Section("Status") {
            switch store.healthSyncState {
            case .unavailable:
                Label("Apple Health is not available on this device.", systemImage: "exclamationmark.circle")
                    .foregroundStyle(.secondary)
            case .notEnabled:
                VStack(alignment: .leading, spacing: 10) {
                    Text("Allow read-only access to Apple Health to start pushing workouts, sleep, and daily metrics to your archive.")
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                    Button("Turn On Apple Health Push") {
                        Task { await enableAndRunBackfill() }
                    }
                    .buttonStyle(.borderedProminent)
                    .tint(TrawlDesign.Colors.matchRed)
                }
                .padding(.vertical, 4)
            case .needsHomeConnection:
                VStack(alignment: .leading, spacing: 8) {
                    Label("Pair with your archive Mac first", systemImage: "macmini")
                        .font(.headline)
                    Text("Connect on the Mac tab using a token created with `--ingest=all`, then Health batches upload automatically.")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                    Button("Open Mac Tab") { store.selectedTab = .homeArchive }
                        .buttonStyle(.bordered)
                }
                .padding(.vertical, 4)
            case .syncing:
                HStack {
                    Text("Reading Apple Health").font(.headline)
                    Spacer()
                    ProgressView().controlSize(.small)
                }
            case .waitingForUnlock:
                Label("Waiting for iPhone to unlock", systemImage: "lock.fill")
            case .backfillIncomplete:
                Label("Older readings still pending", systemImage: "clock.arrow.circlepath")
            case let .tokenNeedsIngestPermission(message):
                VStack(alignment: .leading, spacing: 8) {
                    Label("Pairing token is read-only", systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(TrawlDesign.Colors.warningAmberText)
                        .font(.headline)
                    Text(message)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                    Text("Run `trawl token create iphone --sources=all --ingest=all` on \(store.homeHostName), then reconnect on the Mac tab.")
                        .font(.caption.monospaced())
                        .foregroundStyle(.secondary)
                        .textSelection(.enabled)
                }
                .padding(.vertical, 4)
            case .queued:
                Label("Waiting for \(store.homeHostName) to confirm receipt", systemImage: "tray.full")
            case .collectionChecked:
                Label("Finished checking Apple Health", systemImage: "checkmark.circle")
            case let .failed(message):
                Label(message, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(TrawlDesign.Colors.matchRed)
            }
            if store.isHealthPushEnabled && store.isConnectedToHome {
                healthDeliveryStatus
            }
        }
    }

    @ViewBuilder
    private var healthDeliveryStatus: some View {
        let delivery = store.healthDeliverySummary
        if delivery.pendingBatchCount > 0 {
            LabeledContent("Upload queue on iPhone", value: delivery.pendingBatchCount == 1
                ? "1 batch" : "\(delivery.pendingBatchCount.formatted()) batches")
            if let error = delivery.lastUploadFailureMessage, !delivery.tokenRejectedForIngest {
                Text(error).font(.footnote).foregroundStyle(.secondary)
            }
        }
        if let position = store.mobileLogProgress[.health], position.indexed < position.received {
            if position.applied < position.received {
                Label("Importing on \(store.homeHostName)", systemImage: "tray.and.arrow.down")
            } else {
                Label("Updating search on \(store.homeHostName)", systemImage: "magnifyingglass")
            }
        } else if delivery.uploadedBatchCount > 0 && delivery.pendingBatchCount == 0 {
            if store.mobileLogProgress[.health]?.indexed == UInt64(delivery.uploadedBatchCount) {
                Label("Search index updated", systemImage: "checkmark.circle")
            } else {
                Text("Search status unconfirmed").foregroundStyle(.secondary)
            }
        }
    }

    @ViewBuilder
    private func archiveProgress(_ source: MobileIngestSource, uploaded: Int) -> some View {
        if let position = store.mobileLogProgress[source], position.received >= UInt64(uploaded) {
            if position.applied < position.received {
                LabeledContent("Waiting for import", value: (position.received - position.applied).formatted())
            }
            if position.indexed < position.applied {
                LabeledContent("Waiting for search", value: (position.applied - position.indexed).formatted())
            }
            LabeledContent("Indexed batches", value: position.indexed.formatted())
        } else if uploaded > 0 {
            Text("Search status unconfirmed").foregroundStyle(.secondary)
        }
    }

    @ViewBuilder
    private var countsSection: some View {
        if store.isConnectedToHome {
            let health = store.homeStatus?.trawlerStatuses.first { $0.id.registeredTrawlerIdentity == "health" }
            Section {
                if let health, !health.archiveContentCountsAfterLastSuccessfullyCompletedUpdate.isEmpty {
                    ForEach(health.archiveContentCountsAfterLastSuccessfullyCompletedUpdate, id: \.archiveContentKindDisplayName) { count in
                        let label = count.archiveContentKindDisplayName
                        LabeledContent(label.prefix(1).uppercased() + label.dropFirst(), value: count.archiveContentCount.formatted())
                    }
                    if let updated = health.lastSuccessfullyCompletedArchiveUpdateTime {
                        LabeledContent("Last import", value: updated.formatted(date: .abbreviated, time: .shortened))
                    }
                } else if store.isRefreshingHomeStatus {
                    ProgressView("Checking archive")
                } else {
                    Text("Archive totals unavailable").foregroundStyle(.secondary)
                }
            } header: {
                Text("Health archived on \(store.homeHostName)")
            } footer: {
                if store.homeStatusError != nil, health != nil {
                    Text("Couldn’t refresh the archive. Showing the last confirmed totals.")
                } else if health != nil {
                    Text("Matching workouts from HealthFit and Apple Health count once.")
                }
            }
            .monospacedDigit()
        }
    }

    @ViewBuilder
    private var actionsSection: some View {
        if store.isHealthPushEnabled {
            Section {
                Button {
                    Task { await runInteractiveBackfill(resetAnchors: false) }
                } label: {
                    Label("Sync New Health Data Now", systemImage: "arrow.triangle.2.circlepath")
                }
                .disabled(store.isHealthSyncRunning || !store.isConnectedToHome)

                if store.healthDeliverySummary.pendingBatchCount > 0 {
                    Button {
                        Task { await store.flushPendingHealthBatches() }
                    } label: {
                        Label("Flush Queued Outbox", systemImage: "paperplane.fill")
                    }
                    .disabled(store.isHealthSyncRunning || !store.isConnectedToHome)
                }

                Button("Re-sync Full History", role: .destructive) {
                    confirmFullBackfill = true
                }
                .disabled(store.isHealthSyncRunning || !store.isConnectedToHome)
            } footer: {
                Text("New workouts, sleep, and metrics push automatically in the background and whenever you open OpenTrawl.")
            }
        }
    }

    private var inboxSection: some View {
        let summary = store.inboxOutboxSummary
        return Section {
            LabeledContent("Items received", value: summary.uploadedItemCount.formatted())
            archiveProgress(.inbox, uploaded: summary.uploadedBatchCount)
            if summary.pendingBatchCount > 0 {
                LabeledContent("Queued on iPhone", value: summary.pendingItemCount.formatted())
            }
            if let error = summary.lastUploadFailureMessage, !error.isEmpty {
                Text(error)
                    .font(.caption)
                    .foregroundStyle(TrawlDesign.Colors.warningAmberText)
            }
            if summary.pendingBatchCount > 0 {
                Button {
                    Task { await store.flushPendingInboxBatches() }
                } label: {
                    Label("Upload Pending Drops Now", systemImage: "paperplane.fill")
                }
                .disabled(!store.isConnectedToHome)
            }
        } header: {
            Text("Agent Inbox (Share Sheet & Shortcuts)")
        } footer: {
            Text("Share PDFs, photos, voice memos, links, or notes from any app into OpenTrawl Inbox. Offline items remain on this iPhone until delivery is confirmed.")
        }
        .monospacedDigit()
    }

    private var remindersSection: some View {
        let summary = store.remindersOutboxSummary
        return Section {
            if !store.isRemindersPushEnabled {
                Button("Turn On Apple Reminders Push") {
                    Task { await store.enableRemindersPushAndSync() }
                }
                .buttonStyle(.borderedProminent)
                .tint(.orange)
            } else {
                LabeledContent("Batches received", value: summary.uploadedBatchCount.formatted())
                archiveProgress(.reminders, uploaded: summary.uploadedBatchCount)
                if summary.pendingBatchCount > 0 {
                    LabeledContent("Queued on iPhone", value: summary.pendingBatchCount.formatted())
                }
                if let error = store.remindersSyncError ?? summary.lastUploadFailureMessage, !error.isEmpty {
                    Text(error)
                        .font(.caption)
                        .foregroundStyle(TrawlDesign.Colors.warningAmberText)
                }
                Button {
                    Task { await store.syncRemindersToHome(force: true) }
                } label: {
                    Label(
                        store.isRemindersSyncRunning ? "Syncing Reminders…" : "Sync Reminders Now",
                        systemImage: "checklist"
                    )
                }
                .disabled(store.isRemindersSyncRunning || !store.isConnectedToHome)
            }
        } header: {
            Text("Apple Reminders")
        } footer: {
            Text("Deduplicates seamlessly with Mac Apple Reminders using the same shared schema.")
        }
        .monospacedDigit()
    }

    private var locationSection: some View {
        let summary = store.locationOutboxSummary
        return Section {
            Toggle(
                "Passive Location",
                isOn: Binding(
                    get: { store.isLocationTrackingEnabled },
                    set: { store.setLocationTrackingEnabled($0) }
                )
            )
            LabeledContent("Permission", value: store.locationAuthorizationText)
            LabeledContent("Points and visits received", value: summary.uploadedItemCount.formatted())
            archiveProgress(.location, uploaded: summary.uploadedBatchCount)
            if summary.pendingBatchCount > 0 {
                LabeledContent("Queued on iPhone", value: "\(summary.pendingBatchCount) (\(summary.pendingItemCount) points)")
            }
            if let error = summary.lastUploadFailureMessage, !error.isEmpty {
                Text(error)
                    .font(.caption)
                    .foregroundStyle(TrawlDesign.Colors.warningAmberText)
            }
            if store.isLocationTrackingEnabled {
                Button {
                    Task { await store.flushLocationBufferNow() }
                } label: {
                    Label("Upload Location Buffer Now", systemImage: "location.fill")
                }
                .disabled(!store.isConnectedToHome)
            }
        } header: {
            Text("Location History")
        } footer: {
            Text("Uses a 5 m movement filter. iOS controls when updates pause and resume.")
        }
        .monospacedDigit()
    }

    private func enableAndRunBackfill() async {
        await runCancellableBackgroundWork(
            name: "health-backfill",
            title: "Syncing Apple Health",
            subtitle: "Preparing workouts and sleep"
        ) {
            await store.enableHealthPushAndSync()
        }
    }

    private func runInteractiveBackfill(resetAnchors: Bool) async {
        await runCancellableBackgroundWork(
            name: "health-backfill",
            title: "Syncing Apple Health",
            subtitle: "Pushing batches to \(store.homeHostName)"
        ) {
            if resetAnchors {
                await store.resetHealthSyncAndBackfill()
            } else {
                await store.syncHealthToHome()
            }
        }
    }

    private func runCancellableBackgroundWork(
        name: String,
        title: String,
        subtitle: String,
        operation: @escaping @MainActor () async -> Void
    ) async {
        let workTask = Task { @MainActor in
            await operation()
        }
        let background = InteractiveBackgroundTask(
            name: name,
            title: title,
            subtitle: subtitle,
            onExpire: { workTask.cancel() }
        )
        defer { background.end(success: !workTask.isCancelled) }
        await workTask.value
    }
}

/// Holds a UIKit background task (and an iOS 26 `BGContinuedProcessingTask`
/// when permitted) so user-triggered multi-year Health backfills continue if
/// the user switches apps, cancelling cleanly on system expiration.
@MainActor
private final class InteractiveBackgroundTask {
    private var shortTask: UIBackgroundTaskIdentifier = .invalid
    private var continuedTask: BGTask?
    private var continuedTaskIdentifier: String?
    private let onExpire: @MainActor () -> Void
    private var ended = false

    init(name: String, title: String, subtitle: String, onExpire: @escaping @MainActor () -> Void) {
        self.onExpire = onExpire
        shortTask = UIApplication.shared.beginBackgroundTask(withName: name) { [weak self] in
            MainActor.assumeIsolated {
                guard let self else { return }
                // Only cancel work when no BGContinuedProcessingTask holds our
                // extended background execution slot; otherwise let the
                // continued task's own expiration handler govern cancellation.
                if self.continuedTask == nil && self.continuedTaskIdentifier == nil {
                    self.onExpire()
                }
                self.endShortTask()
            }
        }
        if #available(iOS 26, *) {
            let identifier = "org.opentrawl.ios.work.\(name).\(UUID().uuidString.prefix(8).lowercased())"
            let ok = BGTaskScheduler.shared.register(forTaskWithIdentifier: identifier, using: .main) { [weak self] task in
                MainActor.assumeIsolated {
                    guard let self, !self.ended else {
                        task.setTaskCompleted(success: true)
                        return
                    }
                    self.continuedTask = task
                    task.expirationHandler = { [weak self] in
                        Task { @MainActor in
                            self?.onExpire()
                            self?.end(success: false)
                        }
                    }
                }
            }
            if ok {
                let request = BGContinuedProcessingTaskRequest(identifier: identifier, title: title, subtitle: subtitle)
                request.strategy = .fail
                continuedTaskIdentifier = identifier
                if #available(iOS 27, *) {
                    BGTaskScheduler.shared.submitTaskRequest(request) { _ in }
                } else if (try? BGTaskScheduler.shared.submit(request)) == nil {
                    continuedTaskIdentifier = nil
                }
            }
        }
    }

    func end(success: Bool = true) {
        guard !ended else { return }
        ended = true
        if let continuedTask {
            continuedTask.setTaskCompleted(success: success)
            self.continuedTask = nil
        } else if let continuedTaskIdentifier {
            BGTaskScheduler.shared.cancel(taskRequestWithIdentifier: continuedTaskIdentifier)
        }
        continuedTaskIdentifier = nil
        endShortTask()
    }

    private func endShortTask() {
        guard shortTask != .invalid else { return }
        UIApplication.shared.endBackgroundTask(shortTask)
        shortTask = .invalid
    }
}
