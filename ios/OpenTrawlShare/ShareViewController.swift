import OpenTrawlMobileCore
import SwiftUI
import UIKit
import UniformTypeIdentifiers

@objc(ShareViewController)
final class ShareViewController: UIViewController {
    override func viewDidLoad() {
        super.viewDidLoad()
        let rootView = ShareInboxSheetView(
            extensionContext: extensionContext,
            onDismiss: { [weak self] in
                self?.extensionContext?.completeRequest(returningItems: nil)
            },
            onCancel: { [weak self] in
                let error = NSError(domain: NSCocoaErrorDomain, code: NSUserCancelledError)
                self?.extensionContext?.cancelRequest(withError: error)
            }
        )
        let hosting = UIHostingController(rootView: rootView)
        addChild(hosting)
        hosting.view.translatesAutoresizingMaskIntoConstraints = false
        view.addSubview(hosting.view)
        NSLayoutConstraint.activate([
            hosting.view.topAnchor.constraint(equalTo: view.topAnchor),
            hosting.view.bottomAnchor.constraint(equalTo: view.bottomAnchor),
            hosting.view.leadingAnchor.constraint(equalTo: view.leadingAnchor),
            hosting.view.trailingAnchor.constraint(equalTo: view.trailingAnchor),
        ])
        hosting.didMove(toParent: self)
    }
}

private enum ShareSubmissionState: Equatable {
    case loadingItems
    case ready
    case saving
    case done(headline: String, detail: String, isOffline: Bool)
    case failed(String)
}

private struct ShareInboxSheetView: View {
    let extensionContext: NSExtensionContext?
    let onDismiss: () -> Void
    let onCancel: () -> Void

    @State private var drafts: [PendingInboxDropDraft] = []
    @State private var noteText = ""
    @State private var warningText: String?
    @State private var submissionState: ShareSubmissionState = .loadingItems

    private var canSave: Bool {
        guard !drafts.isEmpty else { return false }
        switch submissionState {
        case .ready, .failed: return true
        default: return false
        }
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("Items to Archive") {
                    if case .loadingItems = submissionState {
                        HStack(spacing: 10) {
                            ProgressView()
                            Text("Reading shared items…")
                                .foregroundStyle(.secondary)
                        }
                    } else if drafts.isEmpty {
                        Text("No readable files, links, or text were attached.")
                            .foregroundStyle(.secondary)
                    } else {
                        ForEach(Array(drafts.enumerated()), id: \.offset) { _, draft in
                            VStack(alignment: .leading, spacing: 3) {
                                Text(displayTitle(for: draft))
                                    .font(.subheadline.weight(.medium))
                                    .lineLimit(2)
                                Text(displaySubtitle(for: draft))
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                                    .lineLimit(1)
                            }
                            .padding(.vertical, 2)
                        }
                    }
                    if let warningText {
                        Text(warningText)
                            .font(.caption)
                            .foregroundStyle(.orange)
                    }
                }

                Section("Context Note (Optional)") {
                    TextField("Why are you saving this? (e.g. tax receipt, contract)", text: $noteText, axis: .vertical)
                        .lineLimit(2...5)
                }

                statusBannerSection
            }
            .navigationTitle("OpenTrawl Inbox")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel", action: onCancel)
                        .disabled(submissionState == .saving)
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Save") {
                        Task { await submitDrops() }
                    }
                    .fontWeight(.semibold)
                    .disabled(!canSave)
                }
            }
            .task {
                await loadSharedItems()
            }
        }
    }

    @ViewBuilder
    private var statusBannerSection: some View {
        switch submissionState {
        case .saving:
            Section {
                HStack(spacing: 10) {
                    ProgressView()
                    Text("Saving to OpenTrawl Inbox…")
                }
            }
        case let .done(headline, detail, isOffline):
            Section {
                VStack(alignment: .leading, spacing: 4) {
                    Label(headline, systemImage: isOffline ? "tray.full.fill" : "checkmark.circle.fill")
                        .font(.headline)
                        .foregroundStyle(isOffline ? .orange : .green)
                    Text(detail)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
                .padding(.vertical, 4)
            }
        case let .failed(message):
            Section {
                Label(message, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(.red)
                    .font(.footnote)
            }
        case .loadingItems, .ready:
            EmptyView()
        }
    }

    private func loadSharedItems() async {
        guard let inputItems = extensionContext?.inputItems as? [NSExtensionItem] else {
            submissionState = .ready
            return
        }
        // Reserve room in a single server batch for notes and metadata.
        let maximumPayloadBytes = 58 * 1024 * 1024
        var usedBytes = 0
        var skippedLargeCount = 0
        var collected: [PendingInboxDropDraft] = []

        for item in inputItems {
            let attributedTitle = item.attributedTitle?.string.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            let attributedContent = item.attributedContentText?.string.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            guard let providers = item.attachments, !providers.isEmpty else {
                if attributedContent.utf8.count > maximumPayloadBytes - usedBytes {
                    skippedLargeCount += 1
                } else if !attributedContent.isEmpty {
                    usedBytes += attributedContent.utf8.count
                    collected.append(PendingInboxDropDraft(
                        title: attributedTitle.isEmpty ? String(attributedContent.prefix(80)) : attributedTitle,
                        sourceApplicationName: "iOS Share Sheet",
                        mimeType: "text/plain",
                        plainText: attributedContent
                    ))
                }
                continue
            }
            for provider in providers {
                let remainingBudget = max(0, maximumPayloadBytes - usedBytes)
                let (draft, skippedTooLarge) = await extractDraft(
                    from: provider,
                    fallbackTitle: attributedTitle,
                    maxBytes: min(InboxDropSubmissionService.maximumItemContentBytes, remainingBudget)
                )
                if skippedTooLarge {
                    skippedLargeCount += 1
                } else if let draft {
                    usedBytes += draft.contentData.count + draft.plainText.utf8.count
                    collected.append(draft)
                }
            }
        }
        if skippedLargeCount > 0 {
            warningText = "Skipped \(skippedLargeCount) attachment(s) exceeding the 50 MB per file or 58 MB total limit."
        }
        drafts = collected
        submissionState = .ready
    }

    private func submitDrops() async {
        guard canSave else { return }
        submissionState = .saving
        let trimmedNote = noteText.trimmingCharacters(in: .whitespacesAndNewlines)
        let annotated = drafts.map { draft -> PendingInboxDropDraft in
            var copy = draft
            if !trimmedNote.isEmpty {
                copy.userNote = trimmedNote
            }
            return copy
        }
        do {
            let result = try await InboxDropSubmissionService.submit(
                drafts: annotated,
                deviceName: UIDevice.current.name
            )
            switch result {
            case let .queued(count):
                submissionState = .done(
                    headline: "Saved on iPhone",
                    detail: "\(count) \(count == 1 ? "item" : "items") queued for upload.",
                    isOffline: false
                )
            case let .savedPendingPairing(count):
                submissionState = .done(
                    headline: "Saved on iPhone",
                    detail: "\(count) \(count == 1 ? "item" : "items") queued. Open OpenTrawl to pair with your archive Mac.",
                    isOffline: true
                )
            }
            try? await Task.sleep(for: .milliseconds(900))
            onDismiss()
        } catch {
            submissionState = .failed(error.localizedDescription)
        }
    }

    private func displayTitle(for draft: PendingInboxDropDraft) -> String {
        if !draft.originalFilename.isEmpty { return draft.originalFilename }
        if !draft.title.isEmpty { return draft.title }
        if !draft.sourceURLString.isEmpty { return draft.sourceURLString }
        return String(draft.plainText.prefix(80))
    }

    private func displaySubtitle(for draft: PendingInboxDropDraft) -> String {
        if !draft.contentData.isEmpty {
            let size = ByteCountFormatter.string(fromByteCount: Int64(draft.contentData.count), countStyle: .file)
            return draft.mimeType.isEmpty ? size : "\(draft.mimeType) · \(size)"
        }
        if !draft.sourceURLString.isEmpty { return "Web link" }
        return "Text note"
    }

    private func extractDraft(
        from provider: NSItemProvider,
        fallbackTitle: String,
        maxBytes: Int
    ) async -> (PendingInboxDropDraft?, Bool) {
        // 1. Check specific rich file types BEFORE URL/text or generic .data.
        // Do NOT include UTType.fileURL here: loadFileRepresentation("public.file-url")
        // returns a tiny text file containing the URL string instead of the target file.
        let specificFileTypes: [UTType] = [.pdf, .audio, .movie, .image]
        for type in specificFileTypes where provider.hasItemConformingToTypeIdentifier(type.identifier) {
            let result = await loadFileRepresentationDraft(
                provider: provider,
                type: type,
                fallbackTitle: fallbackTitle,
                maxBytes: maxBytes
            )
            if result.1 || result.0 != nil {
                return result
            }
            // In-memory screenshot/image shares sometimes expose UIImage without
            // a file representation.
            if type == .image, let imageDraft = await loadInMemoryImageDraft(
                provider: provider,
                fallbackTitle: fallbackTitle,
                maxBytes: maxBytes
            ) {
                return (imageDraft, false)
            }
        }

        // 2. Check Web URLs and plain text BEFORE generic UTType.data (both
        // public.url and public.plain-text conform to public.data).
        if provider.hasItemConformingToTypeIdentifier(UTType.url.identifier),
           let url = await loadURL(provider: provider) {
            if url.isFileURL {
                let accessed = url.startAccessingSecurityScopedResource()
                defer {
                    if accessed {
                        url.stopAccessingSecurityScopedResource()
                    }
                }
                let fileSize = (try? url.resourceValues(forKeys: [.fileSizeKey]).fileSize) ?? 0
                if fileSize > maxBytes {
                    return (nil, true)
                }
                if let data = try? Self.mapAttachment(at: url), !data.isEmpty {
                    guard data.count <= maxBytes else { return (nil, true) }
                    let mime = UTType(filenameExtension: url.pathExtension)?.preferredMIMEType ?? "application/octet-stream"
                    return (PendingInboxDropDraft(
                        title: fallbackTitle.isEmpty ? url.lastPathComponent : fallbackTitle,
                        sourceApplicationName: "iOS Share Sheet",
                        originalFilename: url.lastPathComponent,
                        mimeType: mime,
                        contentData: data
                    ), false)
                }
            } else {
                return (PendingInboxDropDraft(
                    title: fallbackTitle.isEmpty ? (url.host ?? url.absoluteString) : fallbackTitle,
                    sourceApplicationName: "iOS Share Sheet",
                    mimeType: "text/uri-list",
                    sourceURLString: url.absoluteString
                ), false)
            }
        }

        if provider.hasItemConformingToTypeIdentifier(UTType.plainText.identifier),
           let text = await loadPlainText(provider: provider),
           !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            guard text.utf8.count <= maxBytes else { return (nil, true) }
            return (PendingInboxDropDraft(
                title: fallbackTitle.isEmpty ? String(text.prefix(80)) : fallbackTitle,
                sourceApplicationName: "iOS Share Sheet",
                mimeType: "text/plain",
                plainText: text
            ), false)
        }

        // 3. Fallback to generic binary file attachments (e.g. .docx, .xlsx, .zip).
        if provider.hasItemConformingToTypeIdentifier(UTType.data.identifier) {
            return await loadFileRepresentationDraft(
                provider: provider,
                type: .data,
                fallbackTitle: fallbackTitle,
                maxBytes: maxBytes
            )
        }
        return (nil, false)
    }

    // The provider may remove or modify its file as soon as the callback
    // returns. Map a private copy so the extension need not retain all files
    // on the heap alongside the encoded protobuf.
    private nonisolated static func mapAttachment(at url: URL) throws -> Data {
        let copy = URL.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.copyItem(at: url, to: copy)
        defer { try? FileManager.default.removeItem(at: copy) }
        return try Data(contentsOf: copy, options: .alwaysMapped)
    }

    private func loadFileRepresentationDraft(
        provider: NSItemProvider,
        type: UTType,
        fallbackTitle: String,
        maxBytes: Int
    ) async -> (PendingInboxDropDraft?, Bool) {
        await withCheckedContinuation { continuation in
            provider.loadFileRepresentation(forTypeIdentifier: type.identifier) { url, _ in
                guard let url else {
                    continuation.resume(returning: (nil, false))
                    return
                }
                if let size = try? url.resourceValues(forKeys: [.fileSizeKey]).fileSize,
                   size > maxBytes {
                    continuation.resume(returning: (nil, true))
                    return
                }
                guard let data = try? Self.mapAttachment(at: url), !data.isEmpty else {
                    continuation.resume(returning: (nil, false))
                    return
                }
                if data.count > maxBytes {
                    continuation.resume(returning: (nil, true))
                    return
                }
                let filename = url.lastPathComponent.isEmpty
                    ? "shared.\(type.preferredFilenameExtension ?? "bin")"
                    : url.lastPathComponent
                let resolvedType = UTType(filenameExtension: url.pathExtension) ?? type
                let mime = resolvedType.preferredMIMEType ?? "application/octet-stream"
                let draft = PendingInboxDropDraft(
                    title: fallbackTitle.isEmpty ? filename : fallbackTitle,
                    sourceApplicationName: "iOS Share Sheet",
                    originalFilename: filename,
                    mimeType: mime,
                    contentData: data
                )
                continuation.resume(returning: (draft, false))
            }
        }
    }

    private func loadInMemoryImageDraft(
        provider: NSItemProvider,
        fallbackTitle: String,
        maxBytes: Int
    ) async -> PendingInboxDropDraft? {
        guard provider.canLoadObject(ofClass: UIImage.self) else { return nil }
        return await withCheckedContinuation { continuation in
            provider.loadObject(ofClass: UIImage.self) { object, _ in
                guard let image = object as? UIImage,
                      let pngData = image.pngData(),
                      !pngData.isEmpty,
                      pngData.count <= maxBytes else {
                    continuation.resume(returning: nil)
                    return
                }
                let draft = PendingInboxDropDraft(
                    title: fallbackTitle.isEmpty ? "Shared screenshot" : fallbackTitle,
                    sourceApplicationName: "iOS Share Sheet",
                    originalFilename: "screenshot.png",
                    mimeType: "image/png",
                    contentData: pngData
                )
                continuation.resume(returning: draft)
            }
        }
    }

    private func loadURL(provider: NSItemProvider) async -> URL? {
        if provider.canLoadObject(ofClass: URL.self) {
            let loaded: URL? = await withCheckedContinuation { continuation in
                _ = provider.loadObject(ofClass: URL.self) { url, _ in
                    continuation.resume(returning: url)
                }
            }
            if let loaded {
                return loaded
            }
        }
        return await withCheckedContinuation { continuation in
            provider.loadItem(forTypeIdentifier: UTType.url.identifier, options: nil) { item, _ in
                if let url = item as? URL {
                    continuation.resume(returning: url)
                } else if let str = item as? String, let url = URL(string: str.trimmingCharacters(in: .whitespacesAndNewlines)) {
                    continuation.resume(returning: url)
                } else if let data = item as? Data {
                    if let url = URL(dataRepresentation: data, relativeTo: nil) {
                        continuation.resume(returning: url)
                    } else if let str = String(data: data, encoding: .utf8),
                              let url = URL(string: str.trimmingCharacters(in: .whitespacesAndNewlines)) {
                        continuation.resume(returning: url)
                    } else {
                        continuation.resume(returning: nil)
                    }
                } else {
                    continuation.resume(returning: nil)
                }
            }
        }
    }

    private func loadPlainText(provider: NSItemProvider) async -> String? {
        await withCheckedContinuation { continuation in
            provider.loadItem(forTypeIdentifier: UTType.plainText.identifier, options: nil) { item, _ in
                if let str = item as? String {
                    continuation.resume(returning: str)
                } else if let data = item as? Data, let str = String(data: data, encoding: .utf8) {
                    continuation.resume(returning: str)
                } else {
                    continuation.resume(returning: nil)
                }
            }
        }
    }
}
