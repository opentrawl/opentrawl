// Written by AI on 2026.11.24 by model claude opus 5.5, after the Mac app's ResultPreview.swift and record views (opentrawl 97c66b72).
import OpenTrawlMobileCore
import SwiftUI
import TrawlClient
import TrawlSearchCore

/// One record from the archive Mac, opened with `/app/open` and shown the way the Mac app shows it.
struct ArchiveRecordScreen: View {
    let route: ArchiveRecordRoute
    let store: MobileAppStore
    @State private var model: SearchModel?
    @State private var copied = false

    var body: some View {
        Group {
            switch model?.openPhase ?? .loading {
            case .idle, .loading:
                ProgressView("Opening…").frame(maxWidth: .infinity, maxHeight: .infinity)
            case let .loaded(response, record):
                content(record, anchor: response.requestedRecordAnchor)
            case .failed:
                unavailable("OpenTrawl could not read this result. Go back and choose another, or try again.")
            case .timedOut:
                unavailable("Opening this result took too long. Go back and choose another, or try again.")
            }
        }
        .background(Color(uiColor: .systemBackground))
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .topBarTrailing) {
                Button {
                    UIPasteboard.general.string = route.link.globallyRoutableTrawlLink
                    copied = true
                } label: {
                    Label(copied ? "Link Copied" : "Copy Link for AI", systemImage: copied ? "checkmark" : "link")
                }
                .accessibilityHint("Copies a link your AI can open to read this item")
            }
        }
        .task {
            guard model == nil, let model = store.makeSearchModel() else { return }
            self.model = model
            await model.open(link: route.link, anchor: route.anchor)
        }
    }

    private func unavailable(_ detail: String) -> some View {
        ContentUnavailableView {
            Label("Result Unavailable", systemImage: "exclamationmark.circle")
        } description: {
            Text(detail)
        } actions: {
            Button("Try Again") { Task { await model?.open(link: route.link, anchor: route.anchor) } }
        }
    }

    @ViewBuilder private func content(_ record: OpenRecord, anchor: RecordAnchorIdentifier) -> some View {
        let photo = record.recordTrawler.registeredTrawlerIdentity == "photos"
            ? ArchivePhoto(link: route.link, store: store) : nil
        switch record.openedRecordContent {
        case let .messageWithConversationContext(message):
            OpenedMessageView(message: message, targetAnchor: anchor, highlightedTerms: route.highlightedTerms)
        case let .conversation(conversation):
            DocumentScroll(photo: photo) { ConversationRecordView(conversation: conversation, link: route.link) }
        case let .person(person):
            DocumentScroll(photo: photo, target: anchor.recordAnchorIdentifier,
                           scrollsTo: anchor != PersonRecordAnchorIdentifier.personDisplayName) { PersonRecordView(person: person) }
        case let .calendarEvent(event):
            DocumentScroll(photo: photo, target: anchor.recordAnchorIdentifier,
                           scrollsTo: !["", "summary", "description"].contains(anchor.recordAnchorIdentifier)) {
                CalendarEventRecordView(event: event, highlightedTerms: route.highlightedTerms)
            }
        case let .calendar(calendar):
            DocumentScroll(photo: photo) { CalendarRecordView(calendar: calendar) }
        case let .note(note):
            DocumentScroll(photo: photo, target: anchor.recordAnchorIdentifier,
                           scrollsTo: !["", "title", "body"].contains(anchor.recordAnchorIdentifier)) {
                OpenedNoteRecordView(note: note, highlightedTerms: route.highlightedTerms)
            }
        case let .trawlerSpecificRecordPresentation(presentation):
            let detail = presentation.detailPresentation
            // A document (email, post, transaction) opens at the top, so its title, details and the start of its
            // body are readable at once; only a field below the header is scrolled to.
            DocumentScroll(photo: photo, target: anchor.recordAnchorIdentifier,
                           scrollsTo: !anchor.recordAnchorIdentifier.isEmpty && anchor != detail.detailDisplayNameAnchor && anchor != detail.bodyAnchor) {
                TrawlerSpecificRecordView(
                    detail: detail,
                    highlightedTerms: route.highlightedTerms,
                    hidePictureField: photo != nil
                )
            }
        }
    }
}

/// A readable column that opens at the top, or scrolls to the field the search matched.
private struct DocumentScroll<Content: View>: View {
    var photo: ArchivePhoto?
    var target = ""
    var scrollsTo = false
    @ViewBuilder let content: Content

    var body: some View {
        ScrollViewReader { proxy in
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    if let photo { photo }
                    content
                }
                .padding(18)
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            .onAppear { if scrollsTo, !target.isEmpty { proxy.scrollTo(target, anchor: .top) } }
        }
    }
}

// MARK: - Photo

/// The photo itself, fetched through `MobileAppStore` (`/app/photo` + local disk cache).
struct ArchivePhoto: View {
    let link: GloballyRoutableTrawlLink
    let store: MobileAppStore

    private enum Phase {
        case loading
        case loaded(UIImage)
        case unavailable(String)
    }

    @State private var phase: Phase = .loading
    @State private var retryCount = 0

    var body: some View {
        Group {
            switch phase {
            case .loading:
                HStack(spacing: 10) {
                    ProgressView()
                    Text("Fetching photo from \(store.homeHostName)…")
                        .font(TrawlDesign.Typography.meta)
                        .foregroundStyle(.secondary)
                }
                .frame(maxWidth: .infinity, minHeight: 160)
                .background(TrawlDesign.Colors.surface, in: TrawlDesign.Shape.surface)
                .overlay(TrawlDesign.Shape.surface.strokeBorder(TrawlDesign.Colors.hairline, lineWidth: 1))
            case let .loaded(image):
                Image(uiImage: image).resizable().scaledToFit()
                    .clipShape(TrawlDesign.Shape.surface)
                    .overlay(TrawlDesign.Shape.surface.strokeBorder(TrawlDesign.Colors.hairline, lineWidth: 1))
                    .accessibilityLabel("Photo")
            case let .unavailable(message):
                VStack(spacing: 8) {
                    Label("Photo Unavailable", systemImage: "photo.badge.exclamationmark")
                        .font(TrawlDesign.Typography.itemTitle)
                        .foregroundStyle(.secondary)
                    Text(message)
                        .font(TrawlDesign.Typography.meta)
                        .foregroundStyle(.secondary)
                        .multilineTextAlignment(.center)
                    Button("Try Again") { retryCount += 1 }
                        .buttonStyle(.bordered)
                        .controlSize(.small)
                }
                .padding(16)
                .frame(maxWidth: .infinity)
                .background(TrawlDesign.Colors.surface, in: TrawlDesign.Shape.surface)
                .overlay(TrawlDesign.Shape.surface.strokeBorder(TrawlDesign.Colors.hairline, lineWidth: 1))
            }
        }
        .task(id: "\(link.globallyRoutableTrawlLink)-\(retryCount)") {
            phase = .loading
            switch await store.loadRemotePhotoData(for: link) {
            case let .loaded(data):
                guard let image = UIImage(data: data) else {
                    phase = .unavailable("The archive Mac returned an image format iOS could not decode.")
                    return
                }
                let maxDimension: CGFloat = 1600
                let longestSide = max(image.size.width, image.size.height)
                let sized: UIImage
                if longestSide > maxDimension, longestSide > 0 {
                    let scale = maxDimension / longestSide
                    let targetSize = CGSize(
                        width: max(1, (image.size.width * scale).rounded()),
                        height: max(1, (image.size.height * scale).rounded())
                    )
                    sized = await image.byPreparingThumbnail(ofSize: targetSize) ?? image
                } else {
                    sized = image
                }
                phase = .loaded(sized)
            case let .unavailable(message):
                phase = .unavailable(message)
            }
        }
    }
}

// MARK: - Messages

/// The conversation around a message: day dividers, your own messages green on the right, the matched message
/// outlined in red with its matching words in red, scrolled into view.
private struct OpenedMessageView: View {
    let message: OpenedMessageRecordWithConversationContext
    let targetAnchor: RecordAnchorIdentifier
    let highlightedTerms: [String]
    @State private var copied = false

    private var oldestFirst: [MessageRecord] { message.conversationContextMessageRecordsNewestFirst.reversed() }

    var body: some View {
        ScrollViewReader { proxy in
            ScrollView {
                VStack(alignment: .leading, spacing: 14) {
                    header
                    Divider()
                    if message.earlierConversationContextMessagesOmitted { boundary("Earlier messages are not shown.") }
                    LazyVStack(alignment: .leading, spacing: 12) {
                        ForEach(Array(oldestFirst.enumerated()), id: \.element.id) { index, item in
                            if let day = dayHeader(at: index) {
                                DayDivider(date: day).padding(.top, index == 0 ? 0 : 6)
                            }
                            let isOpened = item.canonicalRecordReference == message.openedMessageRecordReference
                            MessageBubble(message: item, isOpened: isOpened, highlightedTerms: isOpened ? highlightedTerms : [])
                                .id(isOpened ? targetAnchor.recordAnchorIdentifier : item.canonicalRecordReference.canonicalArchiveRecordReference)
                        }
                    }
                    if let media = openedMedia { MediaDetails(media: media) }
                    if message.laterConversationContextMessagesOmitted { boundary("Later messages are not shown.") }
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 16)
            }
            .navigationTitle(message.conversationDisplayName)
            .onAppear {
                guard !targetAnchor.recordAnchorIdentifier.isEmpty else { return }
                proxy.scrollTo(targetAnchor.recordAnchorIdentifier, anchor: .center)
            }
        }
    }

    private var header: some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(message.conversationDisplayName).font(TrawlDesign.Typography.pageTitle).textSelection(.enabled)
            let names = message.conversationParticipantDisplayNames
            if !names.isEmpty, names.count != 1 || names.first?.localizedCaseInsensitiveCompare(message.conversationDisplayName) != .orderedSame {
                Text(names.formatted()).font(TrawlDesign.Typography.meta).foregroundStyle(.secondary)
            }
            if !message.conversationTrawlLink.globallyRoutableTrawlLink.isEmpty {
                Button {
                    UIPasteboard.general.string = message.conversationTrawlLink.globallyRoutableTrawlLink
                    copied = true
                } label: {
                    Label(copied ? "Copied" : "Conversation Link", systemImage: copied ? "checkmark" : "link")
                }
                .buttonStyle(.bordered)
                .controlSize(.small)
                .padding(.top, 2)
            }
        }
    }

    private func boundary(_ text: String) -> some View {
        Text(text).font(TrawlDesign.Typography.smallLabel).foregroundStyle(.tertiary).frame(maxWidth: .infinity)
    }

    private var openedMedia: MessageMedia? {
        message.conversationContextMessageRecordsNewestFirst.first { $0.canonicalRecordReference == message.openedMessageRecordReference }?.messageMedia
    }

    private func dayHeader(at index: Int) -> Date? {
        guard let day = oldestFirst[index].messageTime?.date else { return nil }
        guard index > 0, let previous = oldestFirst[index - 1].messageTime?.date else { return day }
        return Calendar.current.isDate(day, inSameDayAs: previous) ? nil : day
    }
}

extension ArchiveRecordAssociatedTimeForDisplay {
    var date: Date {
        switch self {
        case let .exactTime(date), let .calendarDate(date): date
        }
    }
}

private struct DayDivider: View {
    let date: Date

    var body: some View {
        HStack(spacing: 10) {
            Rectangle().fill(.quaternary).frame(height: 1)
            Text(date, format: .dateTime.day().month(.abbreviated).year())
                .font(TrawlDesign.Typography.smallLabel.weight(.medium)).foregroundStyle(.secondary).fixedSize()
            Rectangle().fill(.quaternary).frame(height: 1)
        }
    }
}

private struct MessageBubble: View {
    let message: MessageRecord
    let isOpened: Bool
    let highlightedTerms: [String]

    private var isOwn: Bool { message.messageDirectionRelativeToArchiveOwner == .sentByArchiveOwner }
    private var alignment: Alignment { isOwn ? .trailing : .leading }

    private var senders: [String] {
        message.peopleRelatedToMessage.filter { $0.personRoleInArchiveRecord == .sender || $0.personRoleInArchiveRecord == .author }
            .map(\.personDisplayName)
    }

    var body: some View {
        VStack(alignment: isOwn ? .trailing : .leading, spacing: 4) {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                if !senders.isEmpty {
                    Text(senders.formatted()).font(TrawlDesign.Typography.meta.weight(.semibold))
                }
                switch message.messageTime {
                case let .exactTime(time):
                    Text(time, format: .dateTime.hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
                        .font(TrawlDesign.Typography.smallNumber).foregroundStyle(.secondary)
                case let .calendarDate(date):
                    Text(date, format: .dateTime.day().month().year()).font(TrawlDesign.Typography.smallNumber).foregroundStyle(.secondary)
                case nil:
                    EmptyView()
                }
                if isOpened {
                    Text("· Match").font(TrawlDesign.Typography.smallLabel.weight(.semibold)).foregroundStyle(TrawlDesign.Colors.matchRed)
                }
            }
            .padding(isOwn ? .trailing : .leading, 12)

            Text(RichBodyText.attributedString(for: message.messageTextAndMediaDescription, highlighting: highlightedTerms))
                .font(TrawlDesign.Typography.body)
                .lineSpacing(2)
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
                .padding(.horizontal, 12)
                .padding(.vertical, 9)
                .background(fill, in: TrawlDesign.Shape.surface)
                .overlay {
                    if isOpened {
                        TrawlDesign.Shape.surface.strokeBorder(TrawlDesign.Colors.matchRed, lineWidth: 1.5)
                    } else if isOwn {
                        TrawlDesign.Shape.surface.strokeBorder(TrawlDesign.Colors.ownMessageBubbleBorder, lineWidth: 1)
                    }
                }
        }
        .containerRelativeFrame(.horizontal, alignment: alignment) { width, _ in width * 0.82 }
        .frame(maxWidth: .infinity, alignment: alignment)
    }

    private var fill: Color {
        if isOwn { return TrawlDesign.Colors.ownMessageBubble }
        return isOpened ? TrawlDesign.Colors.matchRed.opacity(0.06) : TrawlDesign.Colors.messageBubble
    }
}

private struct MediaDetails: View {
    let media: MessageMedia

    var body: some View {
        RecordDetailsGrid {
            if !media.messageMediaTitle.isEmpty {
                LabeledContent("Media", value: media.messageMediaTitle)
            } else if let kind = media.messageMediaContentKind {
                LabeledContent("Media", value: kind.messageMediaContentKindDisplayName)
            }
            if let bytes = media.messageMediaByteCount {
                LabeledContent("Size", value: ByteCountFormatter.string(fromByteCount: Int64(bytes), countStyle: .file))
            }
            if let url = media.messageMediaHTTPSURL { LabeledContent("Link") { Link("Open media", destination: url) } }
            if let url = media.messageMediaMetadataHTTPSURL { LabeledContent("Details") { Link("Open media details", destination: url) } }
        }
    }
}

// MARK: - Documents

/// Emails, posts, transactions and every other trawler's own record: title, details grid, then the body with
/// working links.
private struct TrawlerSpecificRecordView: View {
    let detail: TrawlerSpecificCommandDetailPresentation
    let highlightedTerms: [String]
    var hidePictureField = false

    private var visibleFields: [TrawlerSpecificCommandDetailPresentationField] {
        guard hidePictureField else { return detail.fieldsInDisplayOrder }
        return detail.fieldsInDisplayOrder.filter {
            $0.fieldDisplayName.trimmingCharacters(in: .whitespacesAndNewlines) != "Picture"
        }
    }

    private var linkAnchor: RecordAnchorIdentifier {
        detail.detailDisplayNameAnchor ?? RecordAnchorIdentifier(recordAnchorIdentifier: "detail")
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(detail.detailDisplayName).font(TrawlDesign.Typography.pageTitle).textSelection(.enabled)
                .id(detail.detailDisplayNameAnchor?.recordAnchorIdentifier ?? "title")
            if let subtitle = detail.detailSubtitle {
                Text(subtitle).font(TrawlDesign.Typography.meta).foregroundStyle(.secondary).textSelection(.enabled)
            }
        }
        RecordDetailsGrid {
            ForEach(Array(visibleFields.enumerated()), id: \.offset) { index, field in
                LabeledContent {
                    value(field.fieldValue)
                } label: {
                    Text(field.fieldDisplayName)
                }
                .id(field.fieldAnchor?.recordAnchorIdentifier ?? "field_\(index)")
            }
        }
        switch detail.body {
        case let .text(text):
            Text(RichBodyText.attributedString(for: text, highlighting: highlightedTerms))
                .font(TrawlDesign.Typography.body).lineSpacing(3).textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
                .id(detail.bodyAnchor?.recordAnchorIdentifier ?? "body")
        case let .unavailableExplanation(reason):
            Text(reason)
                .font(TrawlDesign.Typography.meta)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
        case nil:
            EmptyView()
        }
        if let footer = detail.detailFooterText {
            Text(footer).font(TrawlDesign.Typography.smallLabel).foregroundStyle(.secondary).textSelection(.enabled)
        }
    }

    @ViewBuilder private func value(_ value: TrawlerSpecificCommandPresentationValue) -> some View {
        switch value {
        case let .text(text):
            Text(RichBodyText.attributedString(for: text)).textSelection(.enabled)
        case let .unsignedCount(count):
            Text(count.formatted()).monospacedDigit()
        case let .archiveRecordAssociatedTime(time):
            AssociatedTimeText(time: time)
        case let .exactMonetaryAmount(amount):
            Text(amount.formattedDisplayString).monospacedDigit()
        case let .globallyRoutableTrawlLink(link):
            NavigationLink(value: ArchiveRoute.record(ArchiveRecordRoute(link: link, anchor: linkAnchor))) {
                Text(link.globallyRoutableTrawlLink).foregroundStyle(TrawlDesign.Colors.selectBlue)
            }
            .buttonStyle(.plain)
        }
    }
}

private struct AssociatedTimeText: View {
    let time: ArchiveRecordAssociatedTimeForDisplay

    var body: some View {
        switch time {
        case let .exactTime(date):
            Text(date, format: .dateTime.day().month().year().hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
        case let .calendarDate(date):
            Text(date, format: .dateTime.day().month().year())
        }
    }
}

private struct CalendarEventRecordView: View {
    let event: CalendarEventRecord
    let highlightedTerms: [String]

    var body: some View {
        Text(event.calendarEventDisplayName).font(TrawlDesign.Typography.pageTitle).textSelection(.enabled).id("summary")
        RecordDetailsGrid {
            if let start = event.calendarEventStartTime { LabeledContent("Starts") { AssociatedTimeText(time: start) } }
            if let end = event.calendarEventEndTime { LabeledContent("Ends") { AssociatedTimeText(time: end) } }
            if !event.calendarDisplayName.isEmpty { LabeledContent("Calendar", value: event.calendarDisplayName) }
            if !event.calendarAccountDisplayName.isEmpty { LabeledContent("Account", value: event.calendarAccountDisplayName) }
            if let annotation = event.calendarOwnerOrPurposeAnnotation {
                LabeledContent("Owner or purpose", value: annotation.calendarOwnerOrPurposeDescription)
            }
            if let location = event.calendarEventLocation {
                if !location.calendarEventLocationDisplayName.isEmpty {
                    LabeledContent("Location", value: location.calendarEventLocationDisplayName).id("location")
                }
                if !location.calendarEventLocationAddress.isEmpty { LabeledContent("Address", value: location.calendarEventLocationAddress) }
            }
            if let organizer = event.calendarEventOrganizer {
                LabeledContent("Organiser", value: organizer.personDisplayName).id("participant")
            }
            if !event.calendarEventAttendees.isEmpty {
                LabeledContent("Attendees", value: event.calendarEventAttendees.map(\.personRelatedToCalendarEvent.personDisplayName)
                    .filter { !$0.isEmpty }.formatted())
            }
            if event.calendarEventIsRecurring { LabeledContent("Repeats", value: "Yes") }
            if let url = event.calendarEventHTTPSURL { LabeledContent("Link") { Link("Open event", destination: url) } }
        }
        if !event.calendarEventDescription.isEmpty {
            Text(RichBodyText.attributedString(for: event.calendarEventDescription, highlighting: highlightedTerms))
                .font(TrawlDesign.Typography.body).lineSpacing(3).textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true).id("description")
        }
    }
}

private struct CalendarRecordView: View {
    let calendar: CalendarRecord

    var body: some View {
        Text(calendar.calendarDisplayName).font(TrawlDesign.Typography.pageTitle)
        RecordDetailsGrid {
            LabeledContent("Account", value: calendar.calendarAccountDisplayName)
            if let annotation = calendar.calendarOwnerOrPurposeAnnotation {
                LabeledContent("Owner or purpose", value: annotation.calendarOwnerOrPurposeDescription)
            }
            LabeledContent("Events", value: calendar.activeOrFutureCalendarEventCount.formatted())
        }
    }
}

private struct OpenedNoteRecordView: View {
    let note: OpenedNoteRecord
    let highlightedTerms: [String]

    var body: some View {
        Text(note.noteDisplayName.isEmpty ? "Note" : note.noteDisplayName)
            .font(TrawlDesign.Typography.pageTitle).textSelection(.enabled).id("title")
        RecordDetailsGrid {
            if !note.noteFolderDisplayName.isEmpty { LabeledContent("Folder", value: note.noteFolderDisplayName) }
            if let created = note.noteCreatedTime { LabeledContent("Created") { AssociatedTimeText(time: .exactTime(created)) } }
            if let modified = note.noteModifiedTime { LabeledContent("Modified") { AssociatedTimeText(time: .exactTime(modified)) } }
            if note.specificRecoveredNoteVersionWasOpened, let version = note.openedNoteVersionTime {
                LabeledContent("Recovered version") { AssociatedTimeText(time: .exactTime(version)) }
            }
            LabeledContent("Versions", value: note.recoveredNoteVersionCount.formatted())
        }
        switch note.openedNoteBody {
        case let .available(text):
            Text(RichBodyText.attributedString(for: text, highlighting: highlightedTerms))
                .font(TrawlDesign.Typography.body).lineSpacing(3).textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true).id("body")
        case .unavailable:
            ContentUnavailableView("Note Unavailable", systemImage: "doc.questionmark",
                                   description: Text("The note text is not available. Choose another result."))
                .id("body")
        }
    }
}

private struct PersonRecordView: View {
    let person: PersonRecord

    var body: some View {
        Text(person.personDisplayName).font(TrawlDesign.Typography.pageTitle).textSelection(.enabled)
            .id(PersonRecordAnchorIdentifier.personDisplayName.recordAnchorIdentifier)
        RecordDetailsGrid {
            if !person.alternativePersonDisplayNames.isEmpty {
                LabeledContent("Known as", value: person.alternativePersonDisplayNames.formatted())
                    .id(PersonRecordAnchorIdentifier.alternativePersonDisplayName.recordAnchorIdentifier)
            }
            if let annotation = person.personRelationshipOrContextAnnotation {
                LabeledContent("Relationship", value: annotation.personRelationshipOrContextDescription)
                    .id(PersonRecordAnchorIdentifier.personRelationshipOrContextDescription.recordAnchorIdentifier)
            }
            ForEach(person.personContactMethodsInDisplayOrder) { method in
                LabeledContent {
                    Text(method.personContactMethodDisplayValue).textSelection(.enabled)
                } label: {
                    Text(method.personContactMethodLabel.isEmpty ? kindName(method.personContactMethodKind) : method.personContactMethodLabel)
                }
                .id(method.personContactMethodKind.recordAnchor.recordAnchorIdentifier)
            }
            if !person.trawlersContributingFactsToPersonRecord.isEmpty {
                LabeledContent("Apps", value: person.trawlersContributingFactsToPersonRecord.map(\.registeredTrawlerDisplayName).formatted())
            }
        }
    }

    private func kindName(_ kind: PersonContactMethodKind) -> String {
        switch kind {
        case .emailAddress: "Email"
        case .phoneNumber: "Phone"
        case .postalAddress: "Address"
        case .accountIdentifier: "Account"
        }
    }
}

private struct ConversationRecordView: View {
    let conversation: ConversationRecord
    let link: GloballyRoutableTrawlLink

    var body: some View {
        Text(conversation.conversationDisplayName).font(TrawlDesign.Typography.pageTitle).textSelection(.enabled)
        RecordDetailsGrid {
            let people = conversation.conversationParticipantIdentitiesObservedByTrawlerArchive.map(\.personDisplayName).filter { !$0.isEmpty }
            if !people.isEmpty {
                LabeledContent("People", value: people.formatted())
            } else if let count = conversation.numberOfDistinctConversationParticipantRecordsObservedByTrawlerArchive {
                LabeledContent("People", value: count.formatted())
            }
            if let last = conversation.mostRecentConversationActivityTime {
                LabeledContent("Last activity") { AssociatedTimeText(time: .exactTime(last)) }
            }
            if let unread = conversation.unreadMessageCount { LabeledContent("Unread", value: unread.formatted()) }
            LabeledContent("Link") { Text(link.globallyRoutableTrawlLink).font(TrawlDesign.Typography.code).textSelection(.enabled) }
        }
    }
}

/// Each `LabeledContent` inside becomes a row: its label in a fixed column, a hairline under it.
struct RecordDetailsGrid<Rows: View>: View {
    @ViewBuilder let rows: Rows

    var body: some View {
        VStack(alignment: .leading, spacing: 0) { rows }
            .labeledContentStyle(RecordDetailsGridRowStyle())
    }
}

private struct RecordDetailsGridRowStyle: LabeledContentStyle {
    func makeBody(configuration: Configuration) -> some View {
        VStack(spacing: 0) {
            HStack(alignment: .firstTextBaseline, spacing: 12) {
                configuration.label
                    .font(TrawlDesign.Typography.meta)
                    .foregroundStyle(.secondary)
                    .frame(width: 104, alignment: .leading)
                configuration.content
                    .font(TrawlDesign.Typography.body)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            .padding(.vertical, 8)
            Divider()
        }
    }
}

// MARK: - Text

/// Body text with real links (Markdown links, "Label (https://…)" pairs, bare URLs shortened for display) and the
/// matching words in bold red.
enum RichBodyText {
    struct LinkReplacement {
        let range: Range<String.Index>
        let displayText: String
        let url: URL
    }

    static func attributedString(for raw: String, highlighting terms: [String] = []) -> AttributedString {
        guard !raw.isEmpty else { return AttributedString() }
        var rendered = AttributedString()
        var cursor = raw.startIndex
        for replacement in linkReplacements(in: raw) {
            if cursor < replacement.range.lowerBound {
                rendered.append(highlighted(String(raw[cursor..<replacement.range.lowerBound]), terms: terms))
            }
            var link = highlighted(replacement.displayText, terms: terms, defaultColor: TrawlDesign.Colors.selectBlue)
            link.link = replacement.url
            link.underlineStyle = .single
            rendered.append(link)
            cursor = replacement.range.upperBound
        }
        if cursor < raw.endIndex { rendered.append(highlighted(String(raw[cursor...]), terms: terms)) }
        return rendered
    }

    static func linkReplacements(in text: String) -> [LinkReplacement] {
        var candidates: [LinkReplacement] = []
        var markdownRanges: [Range<String.Index>] = []
        for match in text.matches(of: /\[([^\]\n]{1,120})\]\((https?:\/\/[^\s\)]+)\)/) {
            let label = String(match.output.1).trimmingCharacters(in: .whitespacesAndNewlines)
            guard !label.isEmpty, let url = URL(string: String(match.output.2)) else { continue }
            candidates.append(LinkReplacement(range: match.range, displayText: label, url: url))
            markdownRanges.append(match.range)
        }
        for match in text.matches(of: /https?:\/\/[^\s<>\]\)\"\']+/) where !markdownRanges.contains(where: { $0.overlaps(match.range) }) {
            let range = trimmingTrailingPunctuation(in: text, range: match.range)
            let string = String(text[range])
            guard let url = URL(string: string) else { continue }
            candidates.append(labelledReplacement(in: text, urlRange: range, url: url)
                ?? LinkReplacement(range: range, displayText: displayText(forBareURL: url, raw: string), url: url))
        }
        candidates.sort {
            $0.range.lowerBound != $1.range.lowerBound ? $0.range.lowerBound < $1.range.lowerBound : $0.range.upperBound > $1.range.upperBound
        }
        var result: [LinkReplacement] = []
        var claimed = text.startIndex
        for candidate in candidates where candidate.range.lowerBound >= claimed {
            result.append(candidate)
            claimed = candidate.range.upperBound
        }
        return result
    }

    /// "Help (https://…)": a short label on the same line just before a URL in brackets.
    private static func labelledReplacement(in text: String, urlRange: Range<String.Index>, url: URL) -> LinkReplacement? {
        guard urlRange.lowerBound > text.startIndex, urlRange.upperBound < text.endIndex else { return nil }
        let open = text.index(before: urlRange.lowerBound)
        guard text[open] == "(", text[urlRange.upperBound] == ")" else { return nil }
        let end = text.index(after: urlRange.upperBound)
        var labelEnd = open
        while labelEnd > text.startIndex, " \t".contains(text[text.index(before: labelEnd)]) { labelEnd = text.index(before: labelEnd) }
        guard labelEnd < open else { return nil }
        var labelStart = labelEnd
        var spaces = 0
        while labelStart > text.startIndex {
            let previous = text.index(before: labelStart)
            let character = text[previous]
            if character.isNewline || "·•|,;:—–".contains(character) { break }
            if character == " " || character == "\t" {
                spaces += 1
                if spaces >= 2 { labelStart = text.index(after: labelStart); break }
            } else {
                spaces = 0
            }
            labelStart = previous
        }
        while labelStart < labelEnd, " \t".contains(text[labelStart]) { labelStart = text.index(after: labelStart) }
        guard labelStart < labelEnd else { return nil }
        let label = String(text[labelStart..<labelEnd])
        let words = label.split(whereSeparator: \.isWhitespace)
        guard label.count <= 40, !words.isEmpty, words.count <= 4, !(label.last.map { ".!?".contains($0) } ?? false),
              label.contains(where: { $0.isLetter || $0.isNumber }) else { return nil }
        return LinkReplacement(range: labelStart..<end, displayText: label, url: url)
    }

    private static func trimmingTrailingPunctuation(in text: String, range: Range<String.Index>) -> Range<String.Index> {
        var end = range.upperBound
        while end > range.lowerBound, ".,;:!?".contains(text[text.index(before: end)]) { end = text.index(before: end) }
        return range.lowerBound..<end
    }

    private static func displayText(forBareURL url: URL, raw: String) -> String {
        guard raw.count > 64 else { return raw }
        guard let host = url.host(), !host.isEmpty else { return String(raw.prefix(63)) + "…" }
        let path = url.path().trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        return path.isEmpty ? "\(host)/…" : "\(host)/\(path.prefix(24))…"
    }

    private static func highlighted(_ text: String, terms: [String], defaultColor: Color? = nil) -> AttributedString {
        var result = AttributedString()
        for segment in HighlightedText.segments(in: text, highlighting: terms) {
            var part = AttributedString(segment.text)
            if segment.isMatch {
                part.inlinePresentationIntent = .stronglyEmphasized
                part.foregroundColor = TrawlDesign.Colors.matchRed
            } else if let defaultColor {
                part.foregroundColor = defaultColor
            }
            result.append(part)
        }
        return result
    }
}

enum HighlightedText {
    struct Segment: Equatable {
        let text: String
        let isMatch: Bool
    }

    /// Splits text into matched and unmatched pieces, longest terms first so overlapping matches stay whole.
    static func segments(in text: String, highlighting rawTerms: [String]) -> [Segment] {
        guard !text.isEmpty else { return [] }
        var seen = Set<String>()
        let terms = rawTerms.map { $0.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty && seen.insert($0.folding(options: [.caseInsensitive, .diacriticInsensitive], locale: .current)).inserted }
            .sorted { $0.count > $1.count }
        guard !terms.isEmpty else { return [Segment(text: text, isMatch: false)] }
        var result: [Segment] = []
        var cursor = text.startIndex
        while cursor < text.endIndex {
            var best: Range<String.Index>?
            for term in terms {
                guard let found = text.range(of: term, options: [.caseInsensitive, .diacriticInsensitive], range: cursor..<text.endIndex) else { continue }
                if best == nil || found.lowerBound < best!.lowerBound || (found.lowerBound == best!.lowerBound && found.upperBound > best!.upperBound) {
                    best = found
                }
            }
            guard let match = best else { break }
            if cursor < match.lowerBound { result.append(Segment(text: String(text[cursor..<match.lowerBound]), isMatch: false)) }
            result.append(Segment(text: String(text[match]), isMatch: true))
            cursor = match.upperBound
        }
        if cursor < text.endIndex { result.append(Segment(text: String(text[cursor...]), isMatch: false)) }
        return result
    }
}
