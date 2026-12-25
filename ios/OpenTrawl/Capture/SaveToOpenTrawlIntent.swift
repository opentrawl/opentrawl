import AppIntents
import Foundation
import OpenTrawlMobileCore
import UIKit
import UniformTypeIdentifiers

struct SaveFileToOpenTrawlIntent: AppIntent {
    static let title: LocalizedStringResource = "Save File to OpenTrawl Inbox"
    static let description = IntentDescription("Archives a PDF, photo, document, or voice memo in your OpenTrawl Agent Inbox. Saves offline if Tailscale is off.")
    static let openAppWhenRun = false

    @Parameter(title: "File")
    var file: IntentFile

    @Parameter(title: "Note")
    var note: String?

    func perform() async throws -> some IntentResult & ProvidesDialog {
        let filename = file.filename
        let mime = file.type?.preferredMIMEType
            ?? UTType(filenameExtension: URL(fileURLWithPath: filename).pathExtension)?.preferredMIMEType
            ?? "application/octet-stream"
        let draft = PendingInboxDropDraft(
            title: filename,
            userNote: note ?? "",
            sourceApplicationName: "Shortcuts",
            originalFilename: filename,
            mimeType: mime,
            contentData: file.data
        )
        let deviceName = await MainActor.run { UIDevice.current.name }
        let result = try await InboxDropSubmissionService.submit(
            drafts: [draft],
            deviceName: deviceName,
            immediateUploadTimeout: 6
        )
        switch result {
        case let .uploadedImmediately(hostName, _):
            return .result(dialog: "Saved \(filename) to \(hostName).")
        case .queuedOffline:
            return .result(dialog: "Saved \(filename) offline. It will upload when Tailscale reconnects.")
        case .savedPendingPairing:
            return .result(dialog: "Saved \(filename) on iPhone. Pair OpenTrawl with your archive Mac to upload.")
        case let .rejectedByServer(reason):
            return .result(dialog: "Archive Mac rejected \(filename): \(reason)")
        }
    }
}

struct SaveNoteToOpenTrawlIntent: AppIntent {
    static let title: LocalizedStringResource = "Save Note to OpenTrawl Inbox"
    static let description = IntentDescription("Saves a text note or link straight into your OpenTrawl Agent Inbox for your agents to process.")
    static let openAppWhenRun = false

    @Parameter(title: "Text")
    var text: String

    @Parameter(title: "Title")
    var title: String?

    @Parameter(title: "Link")
    var url: URL?

    func perform() async throws -> some IntentResult & ProvidesDialog {
        let trimmedTitle = (title ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let draft = PendingInboxDropDraft(
            title: trimmedTitle.isEmpty ? String(text.prefix(80)) : trimmedTitle,
            sourceApplicationName: "Shortcuts",
            mimeType: "text/plain",
            sourceURLString: url?.absoluteString ?? "",
            plainText: text
        )
        let deviceName = await MainActor.run { UIDevice.current.name }
        let result = try await InboxDropSubmissionService.submit(
            drafts: [draft],
            deviceName: deviceName,
            immediateUploadTimeout: 6
        )
        switch result {
        case let .uploadedImmediately(hostName, _):
            return .result(dialog: "Saved note to \(hostName).")
        case .queuedOffline:
            return .result(dialog: "Saved note offline. It will upload when Tailscale reconnects.")
        case .savedPendingPairing:
            return .result(dialog: "Saved note on iPhone. Pair OpenTrawl with your archive Mac to upload.")
        case let .rejectedByServer(reason):
            return .result(dialog: "Archive Mac rejected note: \(reason)")
        }
    }
}

struct OpenTrawlAppShortcutsProvider: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(
            intent: SaveNoteToOpenTrawlIntent(),
            phrases: [
                "Save note to \(.applicationName)",
                "Send to \(.applicationName) inbox",
            ],
            shortTitle: "Save to Inbox",
            systemImageName: "tray.and.arrow.down.fill"
        )
    }
}
