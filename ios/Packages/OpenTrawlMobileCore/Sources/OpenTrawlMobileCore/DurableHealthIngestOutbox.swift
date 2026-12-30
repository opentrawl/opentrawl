import Foundation
import TrawlClient

/// Observed delivery state of the local durable Health ingest outbox.
public struct HealthIngestDeliverySummary: Sendable, Equatable, Codable {
    public var pendingBatchCount: Int
    public var pendingSampleCount: Int
    public var uploadedBatchCount: Int
    public var uploadedSampleCount: Int
    public var uploadedWorkoutCount: Int
    public var uploadedSleepSessionCount: Int
    public var uploadedElectrocardiogramCount: Int
    public var lastUploadedTime: Date?
    public var lastUploadFailureMessage: String?
    public var tokenRejectedForIngest: Bool

    public init(
        pendingBatchCount: Int = 0,
        pendingSampleCount: Int = 0,
        uploadedBatchCount: Int = 0,
        uploadedSampleCount: Int = 0,
        uploadedWorkoutCount: Int = 0,
        uploadedSleepSessionCount: Int = 0,
        uploadedElectrocardiogramCount: Int = 0,
        lastUploadedTime: Date? = nil,
        lastUploadFailureMessage: String? = nil,
        tokenRejectedForIngest: Bool = false
    ) {
        self.pendingBatchCount = pendingBatchCount
        self.pendingSampleCount = pendingSampleCount
        self.uploadedBatchCount = uploadedBatchCount
        self.uploadedSampleCount = uploadedSampleCount
        self.uploadedWorkoutCount = uploadedWorkoutCount
        self.uploadedSleepSessionCount = uploadedSleepSessionCount
        self.uploadedElectrocardiogramCount = uploadedElectrocardiogramCount
        self.lastUploadedTime = lastUploadedTime
        self.lastUploadFailureMessage = lastUploadFailureMessage
        self.tokenRejectedForIngest = tokenRejectedForIngest
    }

    public var totalUploadedRecords: Int {
        uploadedSampleCount + uploadedWorkoutCount + uploadedSleepSessionCount + uploadedElectrocardiogramCount
    }
}

private extension MobileDeliveryTotals {
    var healthSummary: HealthIngestDeliverySummary {
        HealthIngestDeliverySummary(
            pendingBatchCount: pendingBatches,
            pendingSampleCount: pendingItems,
            uploadedBatchCount: uploadedBatches,
            uploadedSampleCount: uploadedItems - workouts - sleepSessions - electrocardiograms,
            uploadedWorkoutCount: workouts,
            uploadedSleepSessionCount: sleepSessions,
            uploadedElectrocardiogramCount: electrocardiograms,
            lastUploadedTime: lastUpload,
            lastUploadFailureMessage: failure,
            tokenRejectedForIngest: denied
        )
    }
}

public actor DurableHealthIngestOutbox {
    private let log: MobileIngestLog
    private var summary = HealthIngestDeliverySummary()

    public init(baseDirectoryURL: URL) throws {
        log = MobileIngestLog(source: .health, rootDirectory: baseDirectoryURL.appending(path: "health", directoryHint: .isDirectory))
        summary = try log.summary().healthSummary
    }

    @discardableResult
    public func enqueue(_ rawBatch: Trawl_Health_HealthKitExportBatch, historical: Bool = false) throws -> String {
        var batch = rawBatch
        if batch.clientBatchIdentifier.isEmpty {
            batch.clientBatchIdentifier = "ios-\(UUID().uuidString.lowercased())"
        }
        _ = try log.stageHealthExportBatch(batch, historical: historical, readyForUpload: true)
        return batch.clientBatchIdentifier
    }

    @discardableResult
    public func stage(_ rawBatch: Trawl_Health_HealthKitExportBatch, historical: Bool = false) throws -> Int {
        try log.stageHealthExportBatch(rawBatch, historical: historical, readyForUpload: false)
    }

    public func markReadyForUpload(historical: Bool? = nil) throws {
        try log.markStagedHealthExportBatchesReady(historical: historical)
    }

    public func currentSummary() -> HealthIngestDeliverySummary {
        do {
            summary = try log.summary().healthSummary
        } catch {
            summary.lastUploadFailureMessage = error.localizedDescription
        }
        return summary
    }


    public func logProgress(using transport: any RemoteArchiveHomeTransport) async throws -> Trawl_App_MobileLogProgress {
        try await log.progress(using: transport)
    }

    @discardableResult
    public func drain(
        using transport: any RemoteArchiveHomeTransport,
        onProgress: (@Sendable (HealthIngestDeliverySummary) async -> Void)? = nil
    ) async -> HealthIngestDeliverySummary {
        await MobileLogUploads.start(log, endpoint: transport.endpointConfiguration)
        let progress = currentSummary()
        await onProgress?(progress)
        return progress
    }

    public func clearFailureState() {
        do {
            try log.clearFailureState()
        } catch {
            summary.lastUploadFailureMessage = error.localizedDescription
        }
    }
}
