import Foundation
import TrawlClient

/// Observed delivery state of the local durable Health ingest outbox.
public struct HealthIngestDeliverySummary: Sendable, Equatable, Codable {
    public var pendingBatchCount: Int
    public var pendingSampleCount: Int
    public var quarantinedBatchCount: Int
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
        quarantinedBatchCount: Int = 0,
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
        self.quarantinedBatchCount = quarantinedBatchCount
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

/// Append-only, crash-safe on-disk queue of immutable `HealthKitExportBatch`
/// binary protobufs. Files are written atomically with
/// `completeUntilFirstUserAuthentication` protection so queued batches can
/// upload even after the iPhone screen locks, never silently delete on I/O
/// errors, and quarantine permanently rejected batches to prevent FIFO head-of-line deadlocks.
public actor DurableHealthIngestOutbox {
    private struct PersistedMetadata: Codable {
        var nextSequenceNumber: UInt64 = 1
        var pendingRecordCountsByFileName: [String: Int] = [:]
        var quarantinedBatchCount: Int = 0
        var uploadedBatchCount: Int = 0
        var uploadedSampleCount: Int = 0
        var uploadedWorkoutCount: Int = 0
        var uploadedSleepSessionCount: Int = 0
        var uploadedElectrocardiogramCount: Int = 0
        var lastUploadedTime: Date?
        var lastUploadFailureMessage: String?
        var tokenRejectedForIngest: Bool = false
    }

    private let baseDirectoryURL: URL
    private let pendingDirectoryURL: URL
    private let quarantineDirectoryURL: URL
    private let metadataFileURL: URL
    private var metadata: PersistedMetadata
    private var isDraining = false

    public init(baseDirectoryURL: URL) throws {
        self.baseDirectoryURL = baseDirectoryURL
        self.pendingDirectoryURL = baseDirectoryURL.appendingPathComponent("pending", isDirectory: true)
        self.quarantineDirectoryURL = baseDirectoryURL.appendingPathComponent("quarantine", isDirectory: true)
        self.metadataFileURL = baseDirectoryURL.appendingPathComponent("outbox-metadata.json", isDirectory: false)
        try FileManager.default.createDirectory(at: pendingDirectoryURL, withIntermediateDirectories: true)
        try FileManager.default.createDirectory(at: quarantineDirectoryURL, withIntermediateDirectories: true)
        Self.applyBackgroundSafeAttributes(to: baseDirectoryURL)
        Self.applyBackgroundSafeAttributes(to: pendingDirectoryURL)
        Self.applyBackgroundSafeAttributes(to: quarantineDirectoryURL)
        var loadedMetadata: PersistedMetadata
        if let encoded = try? Data(contentsOf: metadataFileURL),
           let decoded = try? JSONDecoder().decode(PersistedMetadata.self, from: encoded) {
            loadedMetadata = decoded
        } else {
            loadedMetadata = PersistedMetadata()
        }
        Self.reconcilePendingCountsWithDisk(pendingDirectoryURL: pendingDirectoryURL, metadata: &loadedMetadata)
        self.metadata = loadedMetadata
    }

    /// Appends one immutable protobuf batch atomically to disk. Returns the
    /// assigned `clientBatchIdentifier` stored inside the batch.
    @discardableResult
    public func enqueue(_ rawBatch: Trawl_Health_HealthKitExportBatch) throws -> String {
        var batch = rawBatch
        let sequence = metadata.nextSequenceNumber
        metadata.nextSequenceNumber += 1

        if batch.clientBatchIdentifier.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            let shortUUID = UUID().uuidString.replacingOccurrences(of: "-", with: "").prefix(12).lowercased()
            batch.clientBatchIdentifier = String(format: "ios-%08llu-%@", sequence, String(shortUUID))
        }

        let payload = try batch.serializedData()
        let fileName = String(format: "%012llu-%@.pb", sequence, batch.clientBatchIdentifier)
        let targetURL = pendingDirectoryURL.appendingPathComponent(fileName, isDirectory: false)
        try writeAtomically(payload, to: targetURL)

        let recordCount = Self.recordCount(in: batch)
        metadata.pendingRecordCountsByFileName[fileName] = recordCount
        try persistMetadata()
        return batch.clientBatchIdentifier
    }

    /// O(1) delivery summary derived from tracked metadata rather than re-reading
    /// and decoding every pending protobuf file on disk.
    public func currentSummary() -> HealthIngestDeliverySummary {
        let pendingCount = metadata.pendingRecordCountsByFileName.count
        let pendingSamples = metadata.pendingRecordCountsByFileName.values.reduce(0, +)
        return HealthIngestDeliverySummary(
            pendingBatchCount: pendingCount,
            pendingSampleCount: pendingSamples,
            quarantinedBatchCount: metadata.quarantinedBatchCount,
            uploadedBatchCount: metadata.uploadedBatchCount,
            uploadedSampleCount: metadata.uploadedSampleCount,
            uploadedWorkoutCount: metadata.uploadedWorkoutCount,
            uploadedSleepSessionCount: metadata.uploadedSleepSessionCount,
            uploadedElectrocardiogramCount: metadata.uploadedElectrocardiogramCount,
            lastUploadedTime: metadata.lastUploadedTime,
            lastUploadFailureMessage: metadata.lastUploadFailureMessage,
            tokenRejectedForIngest: metadata.tokenRejectedForIngest
        )
    }

    /// Uploads queued batches in strict FIFO order. Each file is removed only
    /// after server acknowledgement. Transient I/O or network errors leave the
    /// file intact for retry; permanently malformed or 4xx-rejected batches are
    /// moved to `quarantine/` so they never block subsequent batches.
    @discardableResult
    public func drain(
        using transport: any RemoteArchiveHomeTransport,
        onProgress: (@Sendable (HealthIngestDeliverySummary) async -> Void)? = nil
    ) async -> HealthIngestDeliverySummary {
        guard !isDraining else {
            return currentSummary()
        }
        isDraining = true
        defer { isDraining = false }

        let pendingFiles = sortedPendingBatchFiles()
        guard !pendingFiles.isEmpty else {
            return currentSummary()
        }

        for fileURL in pendingFiles {
            if Task.isCancelled { break }
            let fileName = fileURL.lastPathComponent
            guard FileManager.default.fileExists(atPath: fileURL.path) else {
                metadata.pendingRecordCountsByFileName.removeValue(forKey: fileName)
                continue
            }

            // Separate filesystem read errors (transient: retry later) from
            // protobuf decode errors (permanent: quarantine, never silently delete).
            let encoded: Data
            do {
                encoded = try Data(contentsOf: fileURL)
            } catch {
                metadata.lastUploadFailureMessage = "Could not read queued batch from disk: \(error.localizedDescription)"
                try? persistMetadata()
                break
            }

            let batch: Trawl_Health_HealthKitExportBatch
            do {
                batch = try Trawl_Health_HealthKitExportBatch(serializedBytes: encoded)
            } catch {
                quarantineFile(at: fileURL, reason: "Corrupt local protobuf batch moved to quarantine.")
                continue
            }

            do {
                let ack = try await transport.ingestHealthBatch(batch)
                try? FileManager.default.removeItem(at: fileURL)
                metadata.pendingRecordCountsByFileName.removeValue(forKey: fileName)
                if !ack.duplicateBatchAlreadyReceived {
                    metadata.uploadedBatchCount += 1
                    metadata.uploadedSampleCount += Int(ack.stagedSampleCount)
                    metadata.uploadedWorkoutCount += Int(ack.stagedWorkoutCount)
                    metadata.uploadedSleepSessionCount += Int(ack.stagedSleepSessionCount)
                    metadata.uploadedElectrocardiogramCount += Int(ack.stagedElectrocardiogramCount)
                }
                metadata.lastUploadedTime = Date()
                metadata.lastUploadFailureMessage = nil
                metadata.tokenRejectedForIngest = false
                try? persistMetadata()
                if let onProgress {
                    await onProgress(currentSummary())
                }
            } catch let error as TrawlClientError {
                switch error {
                case let .remoteAccessDenied(detail):
                    metadata.tokenRejectedForIngest = true
                    metadata.lastUploadFailureMessage = detail.isEmpty
                        ? "This pairing token is read-only. Create one with --ingest=all on your Mac."
                        : detail
                    try? persistMetadata()
                    return currentSummary()
                case .remoteAuthenticationRequired:
                    metadata.lastUploadFailureMessage = "Sign-in token rejected by the archive Mac."
                    try? persistMetadata()
                    return currentSummary()
                case let .remoteEndpointUnsupported(detail):
                    metadata.lastUploadFailureMessage = detail.isEmpty
                        ? "Archive Mac does not support Health sync yet. Update OpenTrawl on your Mac; queued batches are kept safely."
                        : detail
                    try? persistMetadata()
                    return currentSummary()
                case let .remoteRequestRejected(detail):
                    let quarantined = quarantineFile(
                        at: fileURL,
                        reason: detail.isEmpty ? "Archive Mac rejected one batch (moved to quarantine)." : detail
                    )
                    if !quarantined {
                        return currentSummary()
                    }
                    continue
                default:
                    metadata.lastUploadFailureMessage = error.localizedDescription
                    try? persistMetadata()
                    return currentSummary()
                }
            } catch {
                metadata.lastUploadFailureMessage = error.localizedDescription
                try? persistMetadata()
                return currentSummary()
            }
        }
        return currentSummary()
    }

    public func clearFailureState() {
        metadata.lastUploadFailureMessage = nil
        metadata.tokenRejectedForIngest = false
        try? persistMetadata()
    }

    @discardableResult
    private func quarantineFile(at fileURL: URL, reason: String) -> Bool {
        let fileName = fileURL.lastPathComponent
        let destination = quarantineDirectoryURL.appendingPathComponent(fileName, isDirectory: false)
        do {
            _ = try FileManager.default.replaceItemAt(destination, withItemAt: fileURL)
        } catch {
            metadata.lastUploadFailureMessage = "Could not quarantine rejected batch: \(error.localizedDescription)"
            try? persistMetadata()
            return false
        }
        metadata.pendingRecordCountsByFileName.removeValue(forKey: fileName)
        metadata.quarantinedBatchCount += 1
        metadata.lastUploadFailureMessage = reason
        try? persistMetadata()
        return true
    }

    private static func reconcilePendingCountsWithDisk(
        pendingDirectoryURL: URL,
        metadata: inout PersistedMetadata
    ) {
        let contents = (try? FileManager.default.contentsOfDirectory(
            at: pendingDirectoryURL,
            includingPropertiesForKeys: nil,
            options: [.skipsHiddenFiles]
        )) ?? []
        let files = contents
            .filter { $0.pathExtension == "pb" }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
        var reconciled: [String: Int] = [:]
        var maxSequence: UInt64 = metadata.nextSequenceNumber
        for fileURL in files {
            let name = fileURL.lastPathComponent
            if let prefix = name.split(separator: "-").first, let parsedSeq = UInt64(prefix) {
                maxSequence = max(maxSequence, parsedSeq + 1)
            }
            if let known = metadata.pendingRecordCountsByFileName[name] {
                reconciled[name] = known
            } else if let data = try? Data(contentsOf: fileURL),
                      let batch = try? Trawl_Health_HealthKitExportBatch(serializedBytes: data) {
                reconciled[name] = Self.recordCount(in: batch)
            } else {
                reconciled[name] = 0
            }
        }
        metadata.pendingRecordCountsByFileName = reconciled
        metadata.nextSequenceNumber = maxSequence
    }

    private static func recordCount(in batch: Trawl_Health_HealthKitExportBatch) -> Int {
        batch.samples.count + batch.workouts.count + batch.sleepSessions.count
            + batch.dailyMetrics.count + batch.activitySummaries.count + batch.electrocardiograms.count
    }

    private func sortedPendingBatchFiles() -> [URL] {
        let contents = (try? FileManager.default.contentsOfDirectory(
            at: pendingDirectoryURL,
            includingPropertiesForKeys: nil,
            options: [.skipsHiddenFiles]
        )) ?? []
        return contents
            .filter { $0.pathExtension == "pb" }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
    }

    private func writeAtomically(_ data: Data, to targetURL: URL) throws {
        let parent = targetURL.deletingLastPathComponent()
        let temporaryURL = parent.appendingPathComponent(".tmp-\(UUID().uuidString)-\(targetURL.lastPathComponent)", isDirectory: false)
        #if os(iOS)
        try data.write(to: temporaryURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        #else
        try data.write(to: temporaryURL, options: [.atomic])
        #endif
        Self.applyBackgroundSafeAttributes(to: temporaryURL)
        _ = try FileManager.default.replaceItemAt(targetURL, withItemAt: temporaryURL)
        Self.applyBackgroundSafeAttributes(to: targetURL)
    }

    private func persistMetadata() throws {
        let encoded = try JSONEncoder().encode(metadata)
        try writeAtomically(encoded, to: metadataFileURL)
    }

    private static func applyBackgroundSafeAttributes(to url: URL) {
        var mutableURL = url
        var resourceValues = URLResourceValues()
        resourceValues.isExcludedFromBackup = true
        try? mutableURL.setResourceValues(resourceValues)
        #if os(iOS)
        try? FileManager.default.setAttributes(
            [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication],
            ofItemAtPath: url.path
        )
        #endif
    }
}
