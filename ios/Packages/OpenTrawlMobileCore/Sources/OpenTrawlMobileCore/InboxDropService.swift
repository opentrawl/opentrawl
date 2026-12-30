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
    case queued(itemCount: Int)
    case savedPendingPairing(itemCount: Int)
}

public enum InboxDropSubmissionService {
    public static let maximumItemContentBytes = 50 * 1024 * 1024
    private static let maximumBatchPayloadTargetBytes = 60 * 1024 * 1024

    public static func makeOutbox(rootDirectory: URL? = nil) -> DurableStreamIngestOutbox {
        DurableStreamIngestOutbox(source: .inbox, rootDirectory: rootDirectory)
    }

    public static func submit(
        drafts: [PendingInboxDropDraft],
        deviceName: String,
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
            let itemBytes = item.contentBytes.count + item.plainText.utf8.count
                + item.userNote.utf8.count + item.sourceURL.utf8.count + item.title.utf8.count + 1024
            guard itemBytes <= maximumBatchPayloadTargetBytes else {
                throw CocoaError(.fileReadTooLarge)
            }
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
        for group in groupedItems {
            let batchID = "inbox-\(UUID().uuidString.lowercased())"
            var batch = Trawl_Inbox_InboxDropBatch()
            batch.clientBatchIdentifier = batchID
            batch.deviceName = deviceName
            batch.exportedAt = Google_Protobuf_Timestamp(date: now)
            batch.items = group
            _ = try await targetOutbox.enqueue(batch, batchIdentifier: batchID, itemCount: group.count)
        }

        let config: RemoteArchiveEndpointConfiguration
        if OpenTrawlSharedContainer.inShareExtension {
            guard let endpoint = try? await targetOutbox.shareEndpoint() else {
                await MobileLogUploads.requestBackgroundRetry()
                return .queued(itemCount: items.count)
            }
            config = endpoint
        } else {
            guard let endpoint = OpenTrawlSharedContainer.appEndpoint(credentialStore: credentialStore) else {
                return .savedPendingPairing(itemCount: items.count)
            }
            config = endpoint
        }

        await targetOutbox.drain(using: HTTPTrawlClient(configuration: config))
        return .queued(itemCount: items.count)
    }
}
