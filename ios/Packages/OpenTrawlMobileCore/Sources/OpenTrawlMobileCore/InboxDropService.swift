import CryptoKit
import Foundation
import SwiftProtobuf
import TrawlClient

public struct PendingInboxDropDraft: Sendable {
    public var title: String
    public var userNote: String
    public var sourceApplicationName: String
    public var originalFilename: String
    public var mimeType: String
    public var sourceURLString: String
    public var plainText: String
    public var contentData: Data
    public var tags: [String]

    public init(
        title: String = "",
        userNote: String = "",
        sourceApplicationName: String = "",
        originalFilename: String = "",
        mimeType: String = "",
        sourceURLString: String = "",
        plainText: String = "",
        contentData: Data = Data(),
        tags: [String] = []
    ) {
        self.title = title
        self.userNote = userNote
        self.sourceApplicationName = sourceApplicationName
        self.originalFilename = originalFilename
        self.mimeType = mimeType
        self.sourceURLString = sourceURLString
        self.plainText = plainText
        self.contentData = contentData
        self.tags = tags
    }
}

public enum InboxDropSubmissionResult: Sendable, Equatable {
    case uploadedImmediately(hostName: String, itemCount: Int)
    case queuedOffline(itemCount: Int, reason: String)
    case savedPendingPairing(itemCount: Int)
    case rejectedByServer(reason: String)
}

/// Shared submission pipeline used by the iOS Share Extension, App Intents,
/// and the main OpenTrawl app.
///
/// Large multi-item drops are automatically split into separate batches under
/// the server's 64 MiB payload cap, written atomically to the shared App Group
/// protobuf outbox first so nothing is lost when Tailscale is off, and drained
/// immediately over Tailscale when active.
public enum InboxDropSubmissionService {
    public static let maximumItemContentBytes = 50 * 1024 * 1024
    private static let maximumBatchPayloadTargetBytes = 40 * 1024 * 1024

    public static func makeOutbox(rootDirectory: URL? = nil) -> DurableStreamIngestOutbox {
        DurableStreamIngestOutbox(streamName: "inbox", rootDirectory: rootDirectory)
    }

    public static func submit(
        drafts: [PendingInboxDropDraft],
        deviceName: String,
        immediateUploadTimeout: TimeInterval = 5,
        outbox: DurableStreamIngestOutbox? = nil,
        credentialStore: any SecretCredentialStore = KeychainSecretCredentialStore()
    ) async throws -> InboxDropSubmissionResult {
        guard !drafts.isEmpty else {
            throw NSError(
                domain: "org.opentrawl.inbox",
                code: 1,
                userInfo: [NSLocalizedDescriptionKey: "Nothing to save to OpenTrawl Inbox."]
            )
        }
        let now = Date()
        var items: [Trawl_Inbox_InboxDropItem] = []
        items.reserveCapacity(drafts.count)

        for draft in drafts {
            if draft.contentData.count > maximumItemContentBytes {
                throw NSError(
                    domain: "org.opentrawl.inbox",
                    code: 2,
                    userInfo: [NSLocalizedDescriptionKey: "File exceeds the 50 MB inbox item limit."]
                )
            }
            var item = Trawl_Inbox_InboxDropItem()
            item.clientItemIdentifier = "item-\(UUID().uuidString.lowercased())"
            item.droppedAt = Google_Protobuf_Timestamp(date: now)
            item.sourceDeviceName = deviceName
            item.sourceApplicationName = draft.sourceApplicationName
            item.title = draft.title
            item.userNote = draft.userNote
            item.originalFilename = draft.originalFilename
            item.mimeType = draft.mimeType
            item.sourceURL = draft.sourceURLString
            item.plainText = draft.plainText
            item.contentBytes = draft.contentData
            if !draft.contentData.isEmpty {
                let digest = SHA256.hash(data: draft.contentData)
                item.contentSha256Hex = digest.map { String(format: "%02x", $0) }.joined()
            }
            item.tags = draft.tags
            items.append(item)
        }

        // Split items into size-bounded batches so multiple large attachments
        // never exceed the server's 64 MiB HTTP ingest payload limit.
        var groupedItems: [[Trawl_Inbox_InboxDropItem]] = []
        var currentGroup: [Trawl_Inbox_InboxDropItem] = []
        var currentBytes = 0
        for item in items {
            let itemBytes = item.contentBytes.count + item.plainText.utf8.count + 1024
            if !currentGroup.isEmpty && (currentBytes + itemBytes) > maximumBatchPayloadTargetBytes {
                groupedItems.append(currentGroup)
                currentGroup = []
                currentBytes = 0
            }
            currentGroup.append(item)
            currentBytes += itemBytes
        }
        if !currentGroup.isEmpty {
            groupedItems.append(currentGroup)
        }

        let targetOutbox = outbox ?? makeOutbox()
        for (index, group) in groupedItems.enumerated() {
            let batchID = "inbox-\(Self.timestampSlug(now))-\(index)-\(UUID().uuidString.prefix(8).lowercased())"
            var batch = Trawl_Inbox_InboxDropBatch()
            batch.clientBatchIdentifier = batchID
            batch.deviceName = deviceName
            batch.exportedAt = Google_Protobuf_Timestamp(date: now)
            batch.items = group
            _ = try await targetOutbox.enqueue(batch, batchIdentifier: batchID, itemCount: group.count)
        }

        guard let config = OpenTrawlSharedContainer.loadPairedEndpointConfiguration(
            credentialStore: credentialStore
        ) else {
            return .savedPendingPairing(itemCount: items.count)
        }

        guard HTTPTrawlClient.hasActiveTailscaleTunnel()
            || config.serverBaseURL.scheme?.lowercased() == "https" else {
            return .queuedOffline(
                itemCount: items.count,
                reason: "Tailscale is off — will upload automatically when Tailscale reconnects."
            )
        }

        let client = HTTPTrawlClient(configuration: config)
        let outcome = await targetOutbox.drain(as: Trawl_Inbox_InboxDropBatch.self) { pendingBatch in
            _ = try await client.ingestInboxBatch(pendingBatch, timeout: immediateUploadTimeout)
        }

        let host = config.serverBaseURL.host ?? "archive Mac"
        switch outcome {
        case let .drained(uploaded, quarantined, summary):
            if quarantined > 0 {
                let reason = summary.lastUploadFailureMessage ?? "Archive Mac rejected the dropped batch."
                return .rejectedByServer(reason: reason)
            }
            if uploaded > 0 && summary.pendingBatchCount == 0 {
                return .uploadedImmediately(hostName: host, itemCount: items.count)
            }
            return .queuedOffline(
                itemCount: items.count,
                reason: "Saved to outbox — will finish uploading when \(host) is reachable."
            )
        case .skippedBusy:
            return .queuedOffline(
                itemCount: items.count,
                reason: "Saved to outbox while another upload is in progress."
            )
        case .stoppedOffline(let message, _),
             .stoppedAuthOrScope(let message, _),
             .stoppedEndpointUnsupported(let message, _):
            return .queuedOffline(itemCount: items.count, reason: message)
        }
    }

    private static func timestampSlug(_ date: Date) -> String {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(secondsFromGMT: 0)
        formatter.dateFormat = "yyyyMMdd'T'HHmmss'Z'"
        return formatter.string(from: date)
    }
}
