import BackgroundTasks
import OpenTrawlMobileCore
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
            .refreshable {
                await store.refreshOutboxSummary()
                await store.flushAllPendingOutboxes()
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
                    Text("Workouts, sleep, ECGs, activity rings, and all allowed Apple Health metrics are queued as immutable protobuf batches and pushed straight to \(store.isConnectedToHome ? store.homeHostName : "your archive Mac").")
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
            case let .syncing(headline, detail, fraction):
                VStack(alignment: .leading, spacing: 8) {
                    HStack {
                        Text(headline).font(.headline)
                        Spacer()
                        ProgressView().controlSize(.small)
                    }
                    if let fraction {
                        ProgressView(value: fraction)
                            .tint(TrawlDesign.Colors.matchRed)
                    }
                    Text(detail)
                        .font(.footnote.monospacedDigit())
                        .foregroundStyle(.secondary)
                }
                .padding(.vertical, 4)
            case let .waitingForUnlock(pending):
                Label(
                    "Paused while iPhone is locked (\(pending) queued). Resumes automatically on unlock.",
                    systemImage: "lock.fill"
                )
                .font(.subheadline)
                .foregroundStyle(.secondary)
            case let .backfillIncomplete(summary):
                VStack(alignment: .leading, spacing: 6) {
                    Label("History backfill in progress", systemImage: "clock.arrow.circlepath")
                        .foregroundStyle(TrawlDesign.Colors.selectBlue)
                        .font(.headline)
                    Text("Uploaded \(summary.uploadedBatchCount.formatted()) batches so far, with older Apple Health history still remaining. Tap Sync New Health Data Now while unlocked to continue.")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
                .padding(.vertical, 4)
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
            case let .queuedOffline(pendingBatches, lastError):
                VStack(alignment: .leading, spacing: 6) {
                    Label("\(pendingBatches) \(pendingBatches == 1 ? "batch" : "batches") queued on iPhone", systemImage: "tray.full.fill")
                        .foregroundStyle(TrawlDesign.Colors.warningAmberText)
                        .font(.headline)
                    if let lastError, !lastError.isEmpty {
                        Text(lastError).font(.footnote).foregroundStyle(.secondary)
                    }
                }
                .padding(.vertical, 4)
            case let .upToDate(summary):
                VStack(alignment: .leading, spacing: 4) {
                    if summary.quarantinedBatchCount > 0 {
                        Label(
                            "\(summary.quarantinedBatchCount) rejected \(summary.quarantinedBatchCount == 1 ? "batch" : "batches") quarantined",
                            systemImage: "exclamationmark.triangle.fill"
                        )
                        .foregroundStyle(TrawlDesign.Colors.warningAmberText)
                        .font(.headline)
                        if let detail = summary.lastUploadFailureMessage, !detail.isEmpty {
                            Text(detail)
                                .font(.footnote)
                                .foregroundStyle(.secondary)
                        }
                    } else {
                        Label("Up to date with \(store.homeHostName)", systemImage: "checkmark.circle.fill")
                            .foregroundStyle(.green)
                            .font(.headline)
                    }
                    if let last = summary.lastUploadedTime {
                        Text("Last uploaded " + last.formatted(.relative(presentation: .named)))
                            .font(.footnote)
                            .foregroundStyle(.secondary)
                    } else if summary.quarantinedBatchCount == 0 {
                        Text("Tap Sync Now to send your Apple Health history.")
                            .font(.footnote)
                            .foregroundStyle(.secondary)
                    }
                }
                .padding(.vertical, 4)
            case let .failed(message):
                Label(message, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(TrawlDesign.Colors.matchRed)
            }
        }
    }

    private var countsSection: some View {
        let summary = store.healthDeliverySummary
        return Section("Delivered to \(store.homeHostName)") {
            LabeledContent("Workouts", value: summary.uploadedWorkoutCount.formatted())
            LabeledContent("Sleep stages", value: summary.uploadedSleepSessionCount.formatted())
            LabeledContent("Metric samples", value: summary.uploadedSampleCount.formatted())
            if summary.uploadedElectrocardiogramCount > 0 {
                LabeledContent("ECGs", value: summary.uploadedElectrocardiogramCount.formatted())
            }
            LabeledContent("Uploaded batches", value: summary.uploadedBatchCount.formatted())
            if summary.pendingBatchCount > 0 {
                LabeledContent("Pending in outbox", value: "\(summary.pendingBatchCount) (\(summary.pendingSampleCount.formatted()) records)")
            }
            if summary.quarantinedBatchCount > 0 {
                LabeledContent("Quarantined batches", value: summary.quarantinedBatchCount.formatted())
            }
        }
        .monospacedDigit()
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
            LabeledContent("Delivered drops", value: summary.uploadedItemCount.formatted())
            if summary.pendingBatchCount > 0 {
                LabeledContent("Queued offline", value: "\(summary.pendingBatchCount) (\(summary.pendingItemCount) items)")
            }
            if summary.quarantinedBatchCount > 0 {
                LabeledContent("Quarantined", value: summary.quarantinedBatchCount.formatted())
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
            Text("Share PDFs, photos, voice memos, links, or notes from any app into OpenTrawl Inbox. Drops queue offline when Tailscale is off and upload automatically on reconnect.")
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
                LabeledContent("Delivered batches", value: summary.uploadedBatchCount.formatted())
                if summary.pendingBatchCount > 0 {
                    LabeledContent("Queued offline", value: summary.pendingBatchCount.formatted())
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
                "Passive Location (5m walking tracks)",
                isOn: Binding(
                    get: { store.isLocationTrackingEnabled },
                    set: { store.setLocationTrackingEnabled($0) }
                )
            )
            LabeledContent("Permission", value: store.locationAuthorizationText)
            LabeledContent("Delivered points", value: summary.uploadedItemCount.formatted())
            if summary.pendingBatchCount > 0 {
                LabeledContent("Queued offline", value: "\(summary.pendingBatchCount) (\(summary.pendingItemCount) points)")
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
            Text("Single automatic mode: 5m walking fidelity while moving, auto-pause when stationary, Visit and Significant Location wakeups, and Always permission hides the blue Dynamic Island pill.")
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
