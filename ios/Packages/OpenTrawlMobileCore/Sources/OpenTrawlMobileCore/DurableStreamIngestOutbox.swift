import Foundation
import TrawlClient

public struct StreamOutboxSummary: Sendable, Equatable, Codable {
    public var pendingBatchCount: Int
    public var pendingItemCount: Int
    public var uploadedBatchCount: Int
    public var uploadedItemCount: Int
    public var lastUploadDate: Date?
    public var lastUploadFailureMessage: String?

    public init(
        pendingBatchCount: Int = 0,
        pendingItemCount: Int = 0,
        uploadedBatchCount: Int = 0,
        uploadedItemCount: Int = 0,
        lastUploadDate: Date? = nil,
        lastUploadFailureMessage: String? = nil
    ) {
        self.pendingBatchCount = pendingBatchCount
        self.pendingItemCount = pendingItemCount
        self.uploadedBatchCount = uploadedBatchCount
        self.uploadedItemCount = uploadedItemCount
        self.lastUploadDate = lastUploadDate
        self.lastUploadFailureMessage = lastUploadFailureMessage
    }
}

public actor DurableStreamIngestOutbox {
    private let log: MobileIngestLog
    private let diagnosticLog: MobileSyncDiagnosticLog?
    private var lastSummary = StreamOutboxSummary()

    public init(
        source: MobileIngestSource,
        rootDirectory: URL? = nil,
        diagnosticLog: MobileSyncDiagnosticLog? = nil
    ) {
        self.log = MobileIngestLog(source: source, rootDirectory: rootDirectory)
        self.diagnosticLog = diagnosticLog
    }

    public func enqueue<Batch: MobileIngestBatch>(
        _ batch: Batch,
        batchIdentifier: String,
        itemCount: Int
    ) async throws -> StreamOutboxSummary {
        guard batch.clientBatchIdentifier == batchIdentifier else { throw TrawlClientError.invalidProtobuf }
        try log.append(batch, itemCount: itemCount)
        await diagnosticLog?.record(category: log.source.rawValue, message: "queued \(itemCount) items")
        return summary()
    }

    public func summary() -> StreamOutboxSummary {
        do {
            let delivery = try log.summary()
            lastSummary = StreamOutboxSummary(
                pendingBatchCount: delivery.pendingBatches,
                pendingItemCount: delivery.pendingItems,
                uploadedBatchCount: delivery.uploadedBatches,
                uploadedItemCount: delivery.uploadedItems,
                lastUploadDate: delivery.lastUpload,
                lastUploadFailureMessage: captureFailure ?? delivery.failure
            )
        } catch {
            lastSummary.lastUploadFailureMessage = error.localizedDescription
        }
        return lastSummary
    }

    public func clearFailureState() {
        do {
            try log.clearFailureState()
        } catch {
            lastSummary.lastUploadFailureMessage = error.localizedDescription
        }
    }

    // Only failed writes need to remain in memory. Retry them on the next
    // callback or drain, without assigning a sequence until upload.
    private var unsavedLocation = Trawl_Location_LocationExportBatch()
    private var captureFailure: String?

    func saveLocationObservations(_ observations: Trawl_Location_LocationExportBatch) throws {
        if unsavedLocation.points.isEmpty && unsavedLocation.visits.isEmpty {
            unsavedLocation = observations
        } else {
            unsavedLocation.points.append(contentsOf: observations.points)
            unsavedLocation.visits.append(contentsOf: observations.visits)
        }
        try commitLocationObservations()
    }

    private func commitLocationObservations() throws {
        guard !unsavedLocation.points.isEmpty || !unsavedLocation.visits.isEmpty else { return }
        do {
            try log.saveLocationObservations(unsavedLocation)
            unsavedLocation = .init()
            captureFailure = nil
        } catch {
            captureFailure = error.localizedDescription
            throw error
        }
    }

    func writerID(boundTo archive: URL) throws -> String {
        try log.writerID(boundTo: archive)
    }

    func shareEndpoint() throws -> RemoteArchiveEndpointConfiguration? {
        let cursor = try log.cursor()
        guard log.source == .inbox, let credential = InboxUploadCredential.load(),
              credential.archive.absoluteString == cursor.archive,
              credential.writerID == cursor.writerID else { return nil }
        return RemoteArchiveEndpointConfiguration(serverBaseURL: credential.archive, bearerToken: credential.token)
    }

    public func logProgress(using transport: any RemoteArchiveHomeTransport) async throws -> Trawl_App_MobileLogProgress {
        try await log.progress(using: transport)
    }

    @discardableResult
    public func drain(using transport: any RemoteArchiveHomeTransport) async -> StreamOutboxSummary {
        do {
            try commitLocationObservations()
            try log.requestLocationFlush()
        } catch {
            captureFailure = error.localizedDescription
            await diagnosticLog?.record(category: "location", message: "Local write still pending")
        }
        await MobileLogUploads.start(log, endpoint: transport.endpointConfiguration)
        return summary()
    }
}
