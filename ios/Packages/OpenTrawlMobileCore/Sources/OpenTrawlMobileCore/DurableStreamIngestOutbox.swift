import Darwin
import Foundation
import SwiftProtobuf
import TrawlClient

public struct StreamOutboxSummary: Sendable, Equatable, Codable {
    public var pendingBatchCount: Int
    public var pendingItemCount: Int
    public var uploadedBatchCount: Int
    public var uploadedItemCount: Int
    public var quarantinedBatchCount: Int
    public var lastUploadDate: Date?
    public var lastUploadFailureMessage: String?

    public init(
        pendingBatchCount: Int = 0,
        pendingItemCount: Int = 0,
        uploadedBatchCount: Int = 0,
        uploadedItemCount: Int = 0,
        quarantinedBatchCount: Int = 0,
        lastUploadDate: Date? = nil,
        lastUploadFailureMessage: String? = nil
    ) {
        self.pendingBatchCount = pendingBatchCount
        self.pendingItemCount = pendingItemCount
        self.uploadedBatchCount = uploadedBatchCount
        self.uploadedItemCount = uploadedItemCount
        self.quarantinedBatchCount = quarantinedBatchCount
        self.lastUploadDate = lastUploadDate
        self.lastUploadFailureMessage = lastUploadFailureMessage
    }
}

public enum StreamOutboxDrainOutcome: Sendable, Equatable {
    case drained(uploadedBatches: Int, quarantinedBatches: Int, summary: StreamOutboxSummary)
    case skippedBusy(summary: StreamOutboxSummary)
    case stoppedOffline(message: String, summary: StreamOutboxSummary)
    case stoppedAuthOrScope(message: String, summary: StreamOutboxSummary)
    case stoppedEndpointUnsupported(message: String, summary: StreamOutboxSummary)
}

private struct StreamOutboxMetadata: Codable {
    var uploadedBatchCount: Int = 0
    var uploadedItemCount: Int = 0
    var quarantinedBatchCount: Int = 0
    var pendingItemCountsByFile: [String: Int] = [:]
    var lastUploadDate: Date?
    var lastUploadFailureMessage: String?
}

/// Durable on-disk FIFO protobuf outbox shared between the main OpenTrawl iOS
/// app, the Share Extension, and App Intents for Inbox, Reminders, and Location
/// batches.
///
/// Uses an advisory `flock()` lock file alongside atomic writes so concurrent
/// access from `OpenTrawl.app` and `OpenTrawlShare.appex` never corrupts
/// `metadata.json` or races on pending `.pb` files.
public actor DurableStreamIngestOutbox {
    public let streamName: String
    public let rootDirectory: URL
    private let pendingDirectory: URL
    private let quarantineDirectory: URL
    private let metadataURL: URL
    private let lockFileURL: URL
    private let diagnosticLog: MobileSyncDiagnosticLog
    private var metadata: StreamOutboxMetadata
    private var isDraining = false

    public init(
        streamName: String,
        rootDirectory: URL? = nil,
        diagnosticLog: MobileSyncDiagnosticLog? = nil
    ) {
        self.streamName = streamName
        let resolvedRoot = rootDirectory ?? OpenTrawlSharedContainer.outboxRootDirectory(streamName: streamName)
        self.rootDirectory = resolvedRoot
        self.pendingDirectory = resolvedRoot.appendingPathComponent("pending", isDirectory: true)
        self.quarantineDirectory = resolvedRoot.appendingPathComponent("quarantine", isDirectory: true)
        self.metadataURL = resolvedRoot.appendingPathComponent("metadata.json", isDirectory: false)
        self.lockFileURL = resolvedRoot.appendingPathComponent("outbox.lock", isDirectory: false)
        self.diagnosticLog = diagnosticLog ?? MobileSyncDiagnosticLog(baseDirectoryURL: resolvedRoot)
        Self.ensureDirectories(pending: pendingDirectory, quarantine: quarantineDirectory)
        self.metadata = Self.loadMetadata(from: metadataURL)
    }

    public func enqueueSerializedBatch(
        _ data: Data,
        batchIdentifier: String,
        itemCount: Int
    ) async throws -> StreamOutboxSummary {
        let safeName = Self.sanitizedFileName(batchIdentifier) + ".pb"
        let summary = try withFileLock {
            Self.ensureDirectories(pending: pendingDirectory, quarantine: quarantineDirectory)
            let finalURL = pendingDirectory.appendingPathComponent(safeName, isDirectory: false)
            if !FileManager.default.fileExists(atPath: finalURL.path) {
                try Self.writeAtomically(data, to: finalURL)
            }
            metadata = Self.loadMetadata(from: metadataURL)
            metadata.pendingItemCountsByFile[safeName] = max(itemCount, 1)
            saveMetadataUnlocked()
            return currentSummaryFromDiskUnlocked()
        }
        await diagnosticLog.record(category: streamName, message: "queued \(safeName) (\(data.count) B, \(itemCount) items)")
        return summary
    }

    public func enqueue<Batch: SwiftProtobuf.Message>(
        _ batch: Batch,
        batchIdentifier: String,
        itemCount: Int
    ) async throws -> StreamOutboxSummary {
        let data = try batch.serializedData()
        return try await enqueueSerializedBatch(data, batchIdentifier: batchIdentifier, itemCount: itemCount)
    }

    public func summary() -> StreamOutboxSummary {
        withFileLock {
            metadata = Self.loadMetadata(from: metadataURL)
            return currentSummaryFromDiskUnlocked()
        }
    }

    public func clearFailureState() {
        withFileLock {
            metadata = Self.loadMetadata(from: metadataURL)
            metadata.lastUploadFailureMessage = nil
            saveMetadataUnlocked()
        }
    }

    /// Drains all pending `.pb` batches in deterministic FIFO order using the
    /// supplied protobuf upload closure. Disk reads, deletions, and metadata
    /// updates are serialized across processes with blocking `flock(LOCK_EX)`,
    /// while server-side staging is idempotent by `clientBatchIdentifier`.
    public func drain<Batch: SwiftProtobuf.Message>(
        as batchType: Batch.Type,
        upload: @Sendable (Batch) async throws -> Void
    ) async -> StreamOutboxDrainOutcome {
        if isDraining {
            return .skippedBusy(summary: summary())
        }
        isDraining = true
        defer { isDraining = false }

        let files = withFileLock {
            Self.ensureDirectories(pending: pendingDirectory, quarantine: quarantineDirectory)
            metadata = Self.loadMetadata(from: metadataURL)
            return pendingFilesSortedUnlocked()
        }
        if files.isEmpty {
            return .drained(uploadedBatches: 0, quarantinedBatches: 0, summary: summary())
        }

        var uploadedCount = 0
        var quarantinedCount = 0
        for fileURL in files {
            let fileName = fileURL.lastPathComponent
            let loadedPayload: Result<Data?, Error> = withFileLock {
                guard FileManager.default.fileExists(atPath: fileURL.path) else {
                    return .success(nil)
                }
                return Result { try Data(contentsOf: fileURL) }
            }

            let payload: Data
            switch loadedPayload {
            case .success(nil):
                continue
            case .success(let data?):
                payload = data
            case .failure(let readError):
                await quarantineFile(fileURL, reason: "Unreadable local batch: \(readError.localizedDescription)")
                quarantinedCount += 1
                continue
            }

            let batch: Batch
            do {
                batch = try Batch(serializedBytes: payload)
            } catch {
                await quarantineFile(fileURL, reason: "Corrupted local batch: \(error.localizedDescription)")
                quarantinedCount += 1
                continue
            }

            do {
                try await upload(batch)
                let uploadedItems = withFileLock { () -> Int in
                    guard FileManager.default.fileExists(atPath: fileURL.path) else {
                        metadata = Self.loadMetadata(from: metadataURL)
                        return 0
                    }
                    try? FileManager.default.removeItem(at: fileURL)
                    metadata = Self.loadMetadata(from: metadataURL)
                    let items = metadata.pendingItemCountsByFile.removeValue(forKey: fileName) ?? 1
                    metadata.uploadedBatchCount += 1
                    metadata.uploadedItemCount += items
                    metadata.lastUploadDate = Date()
                    metadata.lastUploadFailureMessage = nil
                    saveMetadataUnlocked()
                    return items
                }
                if uploadedItems > 0 {
                    uploadedCount += 1
                    await diagnosticLog.record(category: streamName, message: "uploaded \(fileName) (\(uploadedItems) items)")
                }
            } catch let clientError as TrawlClientError {
                switch clientError {
                case .remoteAuthenticationRequired, .remoteAccessDenied:
                    let message = clientError.localizedDescription
                    recordFailure(message)
                    await diagnosticLog.record(category: streamName, message: "auth/scope stop on \(fileName): \(message)")
                    return .stoppedAuthOrScope(message: message, summary: summary())
                case .remoteEndpointUnsupported:
                    let message = clientError.localizedDescription
                    recordFailure(message)
                    await diagnosticLog.record(category: streamName, message: "endpoint unsupported on \(fileName): \(message)")
                    return .stoppedEndpointUnsupported(message: message, summary: summary())
                case .remoteRequestRejected:
                    await quarantineFile(fileURL, reason: clientError.localizedDescription)
                    quarantinedCount += 1
                    continue
                case .remoteInsecureTransportRejected, .remoteServerUnreachable, .timedOut, .cancelled:
                    let message = clientError.localizedDescription
                    recordFailure(message)
                    await diagnosticLog.record(category: streamName, message: "offline/paused on \(fileName): \(message)")
                    return .stoppedOffline(message: message, summary: summary())
                default:
                    let message = clientError.localizedDescription
                    recordFailure(message)
                    await diagnosticLog.record(category: streamName, message: "paused on \(fileName): \(message)")
                    return .stoppedOffline(message: message, summary: summary())
                }
            } catch {
                let message = error.localizedDescription
                recordFailure(message)
                await diagnosticLog.record(category: streamName, message: "error on \(fileName): \(message)")
                return .stoppedOffline(message: message, summary: summary())
            }
        }
        return .drained(uploadedBatches: uploadedCount, quarantinedBatches: quarantinedCount, summary: summary())
    }

    private func recordFailure(_ message: String) {
        withFileLock {
            metadata = Self.loadMetadata(from: metadataURL)
            metadata.lastUploadFailureMessage = message
            saveMetadataUnlocked()
        }
    }

    private func quarantineFile(_ fileURL: URL, reason: String) async {
        let fileName = fileURL.lastPathComponent
        let errorMessage: String? = withFileLock {
            Self.ensureDirectories(pending: pendingDirectory, quarantine: quarantineDirectory)
            guard FileManager.default.fileExists(atPath: fileURL.path) else {
                return nil
            }
            let destination = quarantineDirectory.appendingPathComponent(fileName, isDirectory: false)
            do {
                if FileManager.default.fileExists(atPath: destination.path) {
                    try FileManager.default.removeItem(at: destination)
                }
                try FileManager.default.moveItem(at: fileURL, to: destination)
                metadata = Self.loadMetadata(from: metadataURL)
                metadata.pendingItemCountsByFile.removeValue(forKey: fileName)
                metadata.quarantinedBatchCount += 1
                metadata.lastUploadFailureMessage = reason
                saveMetadataUnlocked()
                return nil
            } catch {
                return error.localizedDescription
            }
        }
        if let errorMessage {
            await diagnosticLog.record(category: streamName, message: "failed to quarantine \(fileName): \(errorMessage)")
        } else {
            await diagnosticLog.record(category: streamName, message: "quarantined \(fileName): \(reason)")
        }
    }

    private func withFileLock<T>(_ body: () throws -> T) rethrows -> T {
        Self.ensureDirectories(pending: pendingDirectory, quarantine: quarantineDirectory)
        let fd = open(lockFileURL.path, O_CREAT | O_RDWR, 0o600)
        if fd >= 0 {
            _ = flock(fd, LOCK_EX)
            defer {
                _ = flock(fd, LOCK_UN)
                close(fd)
            }
            return try body()
        }
        return try body()
    }

    private func pendingFilesSortedUnlocked() -> [URL] {
        guard let entries = try? FileManager.default.contentsOfDirectory(
            at: pendingDirectory,
            includingPropertiesForKeys: [.creationDateKey],
            options: [.skipsHiddenFiles]
        ) else {
            return []
        }
        return entries
            .filter { $0.pathExtension == "pb" }
            .sorted { $0.lastPathComponent < $1.lastPathComponent }
    }

    private func currentSummaryFromDiskUnlocked() -> StreamOutboxSummary {
        let pendingFiles = pendingFilesSortedUnlocked()
        let pendingFileNames = Set(pendingFiles.map(\.lastPathComponent))
        var pendingItems = 0
        for name in pendingFileNames {
            pendingItems += metadata.pendingItemCountsByFile[name] ?? 1
        }
        let quarantinedFiles = (try? FileManager.default.contentsOfDirectory(
            at: quarantineDirectory,
            includingPropertiesForKeys: nil,
            options: [.skipsHiddenFiles]
        ))?.filter { $0.pathExtension == "pb" } ?? []
        return StreamOutboxSummary(
            pendingBatchCount: pendingFiles.count,
            pendingItemCount: pendingItems,
            uploadedBatchCount: metadata.uploadedBatchCount,
            uploadedItemCount: metadata.uploadedItemCount,
            quarantinedBatchCount: max(metadata.quarantinedBatchCount, quarantinedFiles.count),
            lastUploadDate: metadata.lastUploadDate,
            lastUploadFailureMessage: metadata.lastUploadFailureMessage
        )
    }

    private func saveMetadataUnlocked() {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        if let data = try? encoder.encode(metadata) {
            try? Self.writeAtomically(data, to: metadataURL)
        }
    }

    private static func writeAtomically(_ data: Data, to url: URL) throws {
        #if os(iOS)
        try data.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        #else
        try data.write(to: url, options: [.atomic])
        #endif
    }

    private static func loadMetadata(from url: URL) -> StreamOutboxMetadata {
        guard let data = try? Data(contentsOf: url) else { return StreamOutboxMetadata() }
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return (try? decoder.decode(StreamOutboxMetadata.self, from: data)) ?? StreamOutboxMetadata()
    }

    private static func ensureDirectories(pending: URL, quarantine: URL) {
        try? FileManager.default.createDirectory(at: pending, withIntermediateDirectories: true)
        try? FileManager.default.createDirectory(at: quarantine, withIntermediateDirectories: true)
    }

    private static func sanitizedFileName(_ raw: String) -> String {
        let allowed = CharacterSet.alphanumerics.union(CharacterSet(charactersIn: "._-"))
        let cleaned = raw.unicodeScalars.map { allowed.contains($0) ? Character($0) : "-" }
        let collapsed = String(cleaned).trimmingCharacters(in: CharacterSet(charactersIn: ".-"))
        if collapsed.isEmpty || collapsed.lowercased() == "applied" {
            return "batch-\(UUID().uuidString.prefix(8).lowercased())"
        }
        return String(collapsed.prefix(72))
    }
}
