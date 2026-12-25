// Written by AI on 2026.11.24 by model claude opus 5.5, after the Mac app's SearchWorkspace.swift and SearchResultsList.swift (opentrawl 97c66b72).
import Observation
import SwiftUI
import TrawlClient
import OpenTrawlMobileCore
import TrawlSearchCore

/// Screens the archive tab pushes.
enum ArchiveRoute: Hashable {
    /// Everything from one app, or from all apps, newest first, optionally between two dates.
    case browse(ArchiveBrowse)
    case record(ArchiveRecordRoute)
}

struct ArchiveBrowse: Hashable {
    var app: RegisteredTrawlerIdentity?
    var earliest: Date?
    var latest: Date?
}

struct ArchiveRecordRoute: Hashable {
    let link: GloballyRoutableTrawlLink
    let anchor: RecordAnchorIdentifier
    /// The words that matched, shown in red inside the record.
    var highlightedTerms: [String] = []
}

/// One search of the archive Mac: the Mac app's `SearchModel` and `SearchInteraction`, plus the per-app counts
/// the filter chips show.
@MainActor @Observable
final class ArchiveSearch {
    let model: SearchModel
    let interaction: SearchInteraction
    private(set) var retryToken = 0
    private var countsFromLastSearchOfAllApps: CountsForAllApps?

    init(client: any TrawlClient, browse: ArchiveBrowse = ArchiveBrowse()) {
        let model = SearchModel(client: client)
        self.model = model
        interaction = SearchInteraction(model: model, registeredTrawler: browse.app)
        interaction.applyScopeAndDateRange(registeredTrawler: browse.app, earliestInclusive: browse.earliest, latestInclusive: browse.latest)
    }

    struct Key: Equatable {
        let query: String
        let app: RegisteredTrawlerIdentity?
        let earliest: Date?
        let latest: Date?
        let retry: Int
    }

    var key: Key {
        Key(query: interaction.query, app: interaction.registeredTrawler,
            earliest: interaction.earliestMatchingArchiveRecordTimeInclusive,
            latest: interaction.latestMatchingArchiveRecordTimeInclusive, retry: retryToken)
    }

    var trimmedQuery: String { interaction.query.trimmingCharacters(in: .whitespacesAndNewlines) }

    var isEmptyBrowse: Bool { trimmedQuery.isEmpty && !interaction.hasActiveDateRange }

    var dateRangeLabel: String? {
        ArchiveTimelineDateRangeFormatting.label(earliestInclusive: interaction.earliestMatchingArchiveRecordTimeInclusive,
                                                 latestInclusive: interaction.latestMatchingArchiveRecordTimeInclusive)
    }

    func run() async {
        await model.search(interaction.query, registeredTrawler: interaction.registeredTrawler,
                           earliestMatchingArchiveRecordTimeInclusive: interaction.earliestMatchingArchiveRecordTimeInclusive,
                           latestMatchingArchiveRecordTimeInclusive: interaction.latestMatchingArchiveRecordTimeInclusive,
                           allowEmptyBrowse: true)
        guard model.phase != .loading, let input = model.committedInput, input.registeredTrawler == nil else { return }
        countsFromLastSearchOfAllApps = CountsForAllApps(
            query: input.query, earliest: input.earliestMatchingArchiveRecordTimeInclusive,
            latest: input.latestMatchingArchiveRecordTimeInclusive,
            byApp: Dictionary(model.trawlerSearchResults.map {
                ($0.registeredTrawler, AppMatchCount(matchCount: $0.totalSearchMatches, isLowerBound: $0.totalSearchMatchesIsLowerBound))
            }, uniquingKeysWith: { _, latest in latest }),
            total: AppMatchCount(matchCount: model.totalMatchedRecordCount, isLowerBound: model.totalMatchedCountIsLowerBound))
    }

    func retry() { retryToken &+= 1 }

    /// A search of one app returns that app's count only; the other chips keep the counts from the last search of
    /// all apps for the same words and dates, so choosing an app never blanks the counts beside it.
    private var matchCounts: [RegisteredTrawlerIdentity: AppMatchCount] {
        var counts = sameSearchOfAllApps?.byApp ?? [:]
        for result in model.trawlerSearchResults {
            counts[result.registeredTrawler] = AppMatchCount(matchCount: result.totalSearchMatches, isLowerBound: result.totalSearchMatchesIsLowerBound)
        }
        return counts
    }

    private var sameSearchOfAllApps: CountsForAllApps? {
        guard interaction.registeredTrawler != nil, let counts = countsFromLastSearchOfAllApps,
              counts.query == trimmedQuery,
              counts.earliest == interaction.earliestMatchingArchiveRecordTimeInclusive,
              counts.latest == interaction.latestMatchingArchiveRecordTimeInclusive else { return nil }
        return counts
    }

    /// Browsing counts every item an app holds; searching counts its matches. Apps with none get no chip.
    func chips(apps: [HomeArchiveSourceSummary]) -> [AppChip] {
        if isEmptyBrowse {
            return apps.filter { $0.isDated && $0.itemCount > 0 }.map { AppChip(app: $0, countText: $0.itemCount.formatted()) }
        }
        let counts = matchCounts
        return apps.compactMap { app in
            guard let count = counts[app.id], count.matchCount > 0 else { return nil }
            return AppChip(app: app, countText: count.text)
        }
    }

    func allAppsCountText(apps: [HomeArchiveSourceSummary]) -> String? {
        if isEmptyBrowse {
            let total = apps.filter(\.isDated).reduce(UInt64(0)) { $0 + $1.itemCount }
            if total > 0 { return total.formatted() }
        }
        if interaction.registeredTrawler == nil {
            guard model.totalMatchedRecordCount > 0 else { return nil }
            return AppMatchCount(matchCount: model.totalMatchedRecordCount, isLowerBound: model.totalMatchedCountIsLowerBound).text
        }
        return sameSearchOfAllApps?.total.text
    }

    /// The matched words of one result, else the words searched for.
    func highlightedTerms(for match: SearchMatch) -> [String] {
        let terms = match.searchMatchPresentation.searchMatchTextFieldsInDisplayOrder
            .flatMap(\.searchMatchTextFragmentsInDisplayOrder)
            .filter(\.searchMatchTextFragmentMatchesSearchQuery)
            .map { $0.searchMatchTextFragmentContent.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
        if !terms.isEmpty { return terms }
        return (model.committedInput?.query ?? "").split(whereSeparator: \.isWhitespace)
            .map { $0.trimmingCharacters(in: CharacterSet(charactersIn: "\"'")) }.filter { !$0.isEmpty }
    }

    private struct CountsForAllApps {
        let query: String
        let earliest: Date?
        let latest: Date?
        let byApp: [RegisteredTrawlerIdentity: AppMatchCount]
        let total: AppMatchCount
    }
}

/// A lower bound shows a plus sign, so a count never looks more exact than it is.
struct AppMatchCount: Equatable {
    let matchCount: UInt64
    let isLowerBound: Bool
    var text: String { isLowerBound ? "\(matchCount.formatted())+" : matchCount.formatted() }
}

struct AppChip: Identifiable {
    let app: HomeArchiveSourceSummary
    let countText: String
    var id: RegisteredTrawlerIdentity { app.id }
}

// MARK: - Results

/// The results of one search: what is shown, the app filters, then the results by month.
struct ArchiveResultsList: View {
    let search: ArchiveSearch
    let apps: [HomeArchiveSourceSummary]
    let onChooseDates: () -> Void

    private var model: SearchModel { search.model }

    var body: some View {
        List {
            Section {
                VStack(alignment: .leading, spacing: 0) {
                    ArchiveResultsContext(search: search)
                    AppFilterChipStrip(search: search, apps: apps, onChooseDates: onChooseDates)
                }
                .listRowInsets(EdgeInsets())
                .listRowSeparator(.hidden)
            }
            switch SearchWorkspaceMode.resolve(phase: model.phase, resultCount: model.searchMatches.count) {
            case .field:
                Section { fieldPrompt }.listRowSeparator(.hidden)
            case .outcome:
                Section { ArchiveSearchOutcome(phase: model.phase, isScoped: search.interaction.registeredTrawler != nil,
                                               timedOutLocally: model.timedOutLocally, onRetry: search.retry) }
                    .listRowSeparator(.hidden)
            case .results:
                if newestFirst {
                    ForEach(monthSections) { section in
                        Section { rows(section.matches) } header: { Text(section.title) }
                    }
                } else {
                    Section { rows(model.searchMatches) }
                }
                if model.loadMoreFailureMessage != nil || model.isLoadingMore || model.canLoadMore {
                    Section { paginationFooter }.listRowSeparator(.hidden)
                }
            }
        }
        .listStyle(.plain)
        .scrollDismissesKeyboard(.immediately)
    }

    @ViewBuilder private var fieldPrompt: some View {
        if search.interaction.registeredTrawler?.registeredTrawlerIdentity == "contacts" {
            ContentUnavailableView("Search Contacts", systemImage: "person.crop.circle",
                                   description: Text("Type a name, email, or phone number to search Contacts."))
        } else {
            ContentUnavailableView("Search Your Archive", systemImage: "magnifyingglass",
                                   description: Text("Type words in the search field or choose dates to browse."))
        }
    }

    private func rows(_ matches: [SearchMatch]) -> some View {
        ForEach(matches) { match in
            NavigationLink(value: ArchiveRoute.record(ArchiveRecordRoute(link: match.trawlLink, anchor: match.recordAnchor,
                                                                         highlightedTerms: search.highlightedTerms(for: match)))) {
                ArchiveResultRow(match: match, app: apps.first { $0.id == match.registeredTrawler })
            }
            .accessibilityIdentifier("archive-result")
        }
    }

    /// Month headings describe a list in date order. A search for words comes back by relevance, where a heading
    /// for every row is noise.
    private var newestFirst: Bool {
        let times = model.searchMatches.compactMap(\.time)
        return zip(times, times.dropFirst()).allSatisfy {
            $0.timeIntervalSinceReferenceDate >= $1.timeIntervalSinceReferenceDate
        }
    }

    private struct MonthSection: Identifiable {
        let id: Int
        let title: String
        var matches: [SearchMatch]
    }

    private var monthSections: [MonthSection] {
        var sections: [MonthSection] = []
        for match in model.searchMatches {
            let title = match.time?.formatted(.dateTime.month(.wide).year()) ?? "Undated"
            if sections.last?.title == title {
                sections[sections.count - 1].matches.append(match)
            } else {
                sections.append(MonthSection(id: sections.count, title: title, matches: [match]))
            }
        }
        return sections
    }

    @ViewBuilder private var paginationFooter: some View {
        if let message = model.loadMoreFailureMessage {
            HStack(spacing: 8) {
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(TrawlDesign.Colors.warningAmber)
                Text(message).font(TrawlDesign.Typography.meta).foregroundStyle(.secondary)
                Spacer()
                Button("Try Again") { Task { await model.loadMore() } }.buttonStyle(.bordered).controlSize(.small)
            }
        } else if model.isLoadingMore {
            HStack(spacing: 8) {
                Spacer()
                ProgressView().controlSize(.small)
                Text("Loading more results…").font(TrawlDesign.Typography.meta).foregroundStyle(.secondary)
                Spacer()
            }
        } else {
            HStack {
                Spacer()
                Button("Load 50 More") { Task { await model.loadMore() } }.buttonStyle(.bordered).controlSize(.small)
                Spacer()
            }
            .onAppear { Task { await model.loadMore() } }
        }
    }
}

/// "Showing 50 of 1,204", or what is still on screen while a new search runs or after it failed.
private struct ArchiveResultsContext: View {
    let search: ArchiveSearch

    var body: some View {
        let model = search.model
        VStack(alignment: .leading, spacing: 4) {
            if let retained = retainedResults {
                Label(retained, systemImage: model.phase == .loading ? "magnifyingglass" : "exclamationmark.triangle")
            } else if model.resultLimit > 0 {
                HStack(alignment: .firstTextBaseline, spacing: TrawlDesign.Space.xs) {
                    Text(summary).font(TrawlDesign.Typography.bodyEmphasis).foregroundStyle(.primary)
                    if search.isEmptyBrowse && search.interaction.registeredTrawler == nil { Text("· Up to today") }
                }
            }
            if model.phase == .partial {
                Label("Some apps could not be searched. Results from other apps are shown.", systemImage: "exclamationmark.triangle")
                    .font(TrawlDesign.Typography.smallLabel)
                    .foregroundStyle(TrawlDesign.Colors.warningAmberText)
            }
        }
        .font(TrawlDesign.Typography.meta)
        .foregroundStyle(.secondary)
        .fixedSize(horizontal: false, vertical: true)
        .padding(.horizontal, 16)
        .padding(.top, 10)
        .padding(.bottom, 8)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var retainedResults: String? {
        let model = search.model
        guard !model.searchMatches.isEmpty else { return nil }
        let query = model.committedInput?.query.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let previous = query.isEmpty ? "the previous search" : "“\(query)”"
        return switch model.phase {
        case .loading: "Showing results for \(previous) while searching."
        case .timedOut: "Showing results for \(previous). The new search timed out. Try again."
        case .failed: "Showing results for \(previous). The new search failed. Try again."
        default: nil
        }
    }

    private var summary: String {
        let model = search.model
        let shown = model.searchMatches.count
        guard shown > 0 else { return "Showing no results" }
        let total = max(UInt64(shown), model.totalMatchedRecordCount)
        if model.isTruncated || total > UInt64(shown) {
            return model.totalMatchedCountIsLowerBound
                ? "Showing \(shown.formatted()) of at least \(total.formatted())"
                : "Showing \(shown.formatted()) of \(total.formatted())"
        }
        return shown == 1 ? "Showing 1 result" : "Showing \(shown.formatted()) results"
    }
}

/// All apps, the active dates as a red chip that clears them, then each app with matches.
private struct AppFilterChipStrip: View {
    let search: ArchiveSearch
    let apps: [HomeArchiveSourceSummary]
    let onChooseDates: () -> Void

    var body: some View {
        ScrollViewReader { proxy in
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 6) {
                chip(app: nil, name: "All", countText: search.allAppsCountText(apps: apps))
                if let label = search.dateRangeLabel {
                    Button { search.interaction.clearDateRange() } label: {
                        HStack(spacing: 5) {
                            Text(label)
                            Image(systemName: "xmark").imageScale(.small)
                        }
                        .font(TrawlDesign.Typography.meta.weight(.medium))
                        .foregroundStyle(TrawlDesign.Colors.matchRed)
                        .padding(.horizontal, 10)
                        .frame(height: 30)
                        .background(TrawlDesign.Colors.matchRed.opacity(0.10), in: TrawlDesign.Shape.control)
                        .contentShape(TrawlDesign.Shape.control)
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Clear dates: \(label)")
                } else {
                    Button(action: onChooseDates) {
                        HStack(spacing: 5) {
                            Image(systemName: "calendar")
                            Text("Dates")
                        }
                            .font(TrawlDesign.Typography.meta.weight(.medium))
                            .foregroundStyle(Color.primary)
                            .padding(.horizontal, 10)
                            .frame(height: 30)
                            .background(TrawlDesign.Colors.messageBubble, in: TrawlDesign.Shape.control)
                            .contentShape(TrawlDesign.Shape.control)
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel("Choose dates")
                }
                ForEach(search.chips(apps: apps)) { chip in
                    self.chip(app: chip.app, name: chip.app.displayName, countText: chip.countText).id(chip.id)
                }
            }
            .padding(.horizontal, 16)
            .padding(.bottom, 10)
        }
        .onAppear {
            if let selected = search.interaction.registeredTrawler { proxy.scrollTo(selected, anchor: .center) }
        }
        }
    }

    private func chip(app: HomeArchiveSourceSummary?, name: String, countText: String?) -> some View {
        let selected = search.interaction.registeredTrawler == app?.id
        return Button { search.interaction.changeScope(to: app?.id) } label: {
            HStack(spacing: 5) {
                if let app { ArchiveAppIcon(branding: ArchiveAppBranding(source: app), size: 16) }
                Text(name)
                    .font(TrawlDesign.Typography.meta.weight(.medium))
                    .foregroundStyle(selected ? Color.white : Color.primary)
                if let countText {
                    Text(countText)
                        .font(TrawlDesign.Typography.smallNumber)
                        .foregroundStyle(selected ? Color.white.opacity(0.85) : Color.secondary)
                }
            }
            .padding(.horizontal, 10)
            .frame(height: 30)
            .background(selected ? TrawlDesign.Colors.selectBlue : TrawlDesign.Colors.messageBubble, in: TrawlDesign.Shape.control)
            .contentShape(TrawlDesign.Shape.control)
        }
        .buttonStyle(.plain)
        .accessibilityLabel(countText.map { "\(name), \($0)" } ?? name)
        .accessibilityAddTraits(selected ? .isSelected : [])
    }
}

/// No results, or why there are none, with a way to try again.
struct ArchiveSearchOutcome: View {
    let phase: SearchPhase
    let isScoped: Bool
    let timedOutLocally: Bool
    let onRetry: () -> Void

    var body: some View {
        if phase == .loading {
            ProgressView("Searching…").frame(maxWidth: .infinity).padding(.vertical, 40)
        } else {
            VStack(spacing: 14) {
                Image(systemName: phase == .complete ? "magnifyingglass" : "exclamationmark.circle")
                    .font(TrawlDesign.Typography.pageTitle).imageScale(.large).foregroundStyle(.secondary)
                VStack(spacing: 6) {
                    Text(title).font(TrawlDesign.Typography.itemTitle)
                    Text(detail.isEmpty ? "Try different words or clear your filters." : detail)
                        .font(TrawlDesign.Typography.body).foregroundStyle(.secondary).multilineTextAlignment(.center)
                }
                if showsRetry {
                    Button("Try Again", action: onRetry).buttonStyle(.borderedProminent).tint(TrawlDesign.Colors.selectBlue)
                }
            }
            .frame(maxWidth: .infinity)
            .padding(.vertical, 32)
            .padding(.horizontal, 12)
        }
    }

    private var showsRetry: Bool {
        switch phase {
        case .failed, .timedOut: true
        default: false
        }
    }

    private var title: String {
        switch phase {
        case .complete, .partial: "No Matches"
        case .skipped, .failed: "Search Unavailable"
        case .timedOut: "Search Timed Out"
        case .idle, .loading: "Search"
        }
    }

    private var detail: String {
        switch phase {
        case .complete, .idle, .loading: ""
        case .partial: isScoped ? "This app could not be searched. Try again." : "Some apps could not be searched. Try again, or search one app."
        case .skipped: isScoped ? "This app is not available for search. Try another app." : "Some apps are not available for search. Try another app."
        case let .failed(message):
            message.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "Search failed. Try again." : message
        case .timedOut:
            timedOutLocally ? "Search stopped after \(SearchModel.defaultWaitSeconds) seconds. Try again." : "Search timed out. Try again."
        }
    }
}

// MARK: - Row

/// One result: the app's icon, a bold title, the date, then one line of its text with the matching words in red,
/// or who and where when it has no text to quote.
struct ArchiveResultRow: View {
    let match: SearchMatch
    let app: HomeArchiveSourceSummary?

    private var presentation: SearchMatchPresentation { match.searchMatchPresentation }
    private var appName: String { app?.displayName ?? presentation.registeredTrawlerDisplayName }

    var body: some View {
        HStack(alignment: .top, spacing: TrawlDesign.Space.sm + 2) {
            ArchiveAppIcon(branding: app.map(ArchiveAppBranding.init(source:)) ?? .fallback, size: 24).padding(.top, 1)
            VStack(alignment: .leading, spacing: 3) {
                HStack(alignment: .firstTextBaseline, spacing: TrawlDesign.Space.sm) {
                    Text(displayTitle).font(TrawlDesign.Typography.itemTitle).lineLimit(1)
                    Spacer(minLength: 0)
                    if let formattedTime {
                        Text(formattedTime).font(TrawlDesign.Typography.smallNumber).foregroundStyle(.secondary).fixedSize()
                    }
                }
                if let matchingTextLine {
                    matchingTextLine.font(TrawlDesign.Typography.body).foregroundStyle(.secondary).lineLimit(2)
                } else if !peopleAndPlacesLine.isEmpty {
                    Text(peopleAndPlacesLine).font(TrawlDesign.Typography.body).foregroundStyle(.secondary).lineLimit(1)
                }
            }
        }
        .padding(.vertical, 4)
        .accessibilityElement(children: .combine)
    }

    private static let genericTwitterRoleTitles: Set<String> = ["like", "bookmark", "post", "repost", "mention", "reply", "dm"]

    private var displayTitle: String {
        let trimmed = match.title.trimmingCharacters(in: .whitespacesAndNewlines)
        if Self.isRawChatIdentifier(trimmed)
            || (match.registeredTrawler?.registeredTrawlerIdentity == "twitter" && Self.genericTwitterRoleTitles.contains(trimmed.lowercased())) {
            if let person = presentation.peopleRelatedToMatchingRecord
                .map({ $0.personDisplayName.trimmingCharacters(in: .whitespacesAndNewlines) })
                .first(where: { !$0.isEmpty && !Self.isRawChatIdentifier($0) }) {
                return person
            }
            if Self.isRawChatIdentifier(trimmed) { return "\(appName) conversation" }
        }
        return trimmed.isEmpty ? appName : trimmed
    }

    private var senderName: String? {
        presentation.peopleRelatedToMatchingRecord
            .filter { $0.personRoleInArchiveRecord == .sender || $0.personRoleInArchiveRecord == .author }
            .map { Self.stripEmailEcho($0.personDisplayName.trimmingCharacters(in: .whitespacesAndNewlines)) }
            .first { !$0.isEmpty && !Self.isRawChatIdentifier($0) && $0.localizedCaseInsensitiveCompare(displayTitle) != .orderedSame }
    }

    private var peopleAndPlacesLine: String {
        let container = presentation.digitalContainerNamesNearestToBroadest.map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }.joined(separator: " › ")
        let places = presentation.physicalPlaceNamesSpecificToBroadest.map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }.joined(separator: " › ")
        return [peopleSummary(container: container), places].filter { !$0.isEmpty }.joined(separator: " · ")
    }

    private func peopleSummary(container: String) -> String {
        let titleKey = displayTitle.lowercased()
        var seen = Set<String>()
        var senders: [String] = []
        var others: [String] = []
        for person in presentation.peopleRelatedToMatchingRecord {
            let cleaned = Self.stripEmailEcho(person.personDisplayName.trimmingCharacters(in: .whitespacesAndNewlines))
            let key = cleaned.lowercased()
            guard !key.isEmpty, key != titleKey, !Self.isRawChatIdentifier(cleaned), seen.insert(key).inserted else { continue }
            switch person.personRoleInArchiveRecord {
            case .sender: senders.append(cleaned)
            case .recipient: if senders.isEmpty { others.append(cleaned) }
            case .organizer: others.append("Organizer: \(cleaned)")
            case .attendee: others.append("Attendee: \(cleaned)")
            case .author, .participant, nil: others.append(cleaned)
            }
        }
        if !senders.isEmpty { return senders.joined(separator: ", ") }
        if !others.isEmpty { return others.joined(separator: ", ") }
        if !container.isEmpty, container.lowercased() != titleKey, !Self.isRawChatIdentifier(container) { return container }
        return ""
    }

    /// The record's text with the sender in front and the words that matched the search in red.
    private var matchingTextLine: Text? {
        let fields = presentation.searchMatchTextFieldsInDisplayOrder
        guard let field = fields.first(where: { $0.searchMatchTextFragmentsInDisplayOrder.contains(where: \.searchMatchTextFragmentMatchesSearchQuery) })
            ?? fields.first(where: { $0.searchMatchTextFragmentsInDisplayOrder.contains { !$0.searchMatchTextFragmentContent.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty } })
        else { return nil }

        var pieces = field.searchMatchTextFragmentsInDisplayOrder
            .map { (text: $0.searchMatchTextFragmentContent.replacing(#/\s+/#, with: " "), isMatch: $0.searchMatchTextFragmentMatchesSearchQuery) }
            .filter { !$0.text.isEmpty }
        if let firstMatch = pieces.firstIndex(where: \.isMatch), firstMatch > 0 {
            let before = pieces[..<firstMatch].map(\.text).joined()
            pieces.replaceSubrange(..<firstMatch, with: [(text: Self.endOfText(before), isMatch: false)])
        }
        if !pieces.isEmpty { pieces[0].text = String(pieces[0].text.drop(while: \.isWhitespace)) }
        guard pieces.contains(where: { !$0.text.isEmpty }) else { return nil }

        let fieldName = field.searchMatchTextFieldName.trimmingCharacters(in: .whitespacesAndNewlines)
        var line = Text("")
        if let label = senderName ?? (fieldName.isEmpty ? nil : fieldName) { line = Text("\(label): ") }
        for piece in pieces {
            let text = piece.isMatch ? Text(piece.text).bold().foregroundColor(TrawlDesign.Colors.matchRed) : Text(piece.text)
            line = Text("\(line)\(text)")
        }
        return line
    }

    /// Keeps the first matched word on the visible part of the row.
    private static func endOfText(_ text: String) -> String {
        let longest = 28
        guard text.count > longest else { return text }
        let ending = text.suffix(longest)
        guard let space = ending.firstIndex(of: " ") else { return "…\(ending)" }
        return "…\(ending[ending.index(after: space)...])"
    }

    private var formattedTime: String? {
        guard let time = match.time else { return nil }
        if match.associatedTimeHasNoTimeOfDay {
            var format = Date.FormatStyle.dateTime.year().month(.abbreviated).day()
            format.timeZone = .gmt
            return time.formatted(format)
        }
        if Calendar.current.isDate(time, equalTo: .now, toGranularity: .year) {
            return time.formatted(.dateTime.day().month(.abbreviated).hour(.twoDigits(amPM: .omitted)).minute(.twoDigits))
        }
        return time.formatted(.dateTime.day().month(.abbreviated).year())
    }

    private static func isRawChatIdentifier(_ text: String) -> Bool {
        guard text.hasPrefix("chat"), text.count >= 12 else { return false }
        return text.dropFirst(4).allSatisfy(\.isNumber)
    }

    /// "Name <email@host>" becomes "Name".
    private static func stripEmailEcho(_ text: String) -> String {
        let tokens = text.split(separator: " ")
        guard tokens.count >= 2, let last = tokens.last, last.contains("@") else { return text }
        let name = tokens.dropLast().joined(separator: " ").trimmingCharacters(in: CharacterSet(charactersIn: " <>\""))
        return name.isEmpty ? text : name
    }
}

// MARK: - Dates

/// Quick ranges, or From and To.
struct ArchiveDateRangeSheet: View {
    let search: ArchiveSearch
    @Environment(\.dismiss) private var dismiss
    @State private var from = Calendar.current.date(byAdding: .day, value: -30, to: .now) ?? .now
    @State private var to = Date.now

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    HStack(spacing: TrawlDesign.Space.sm) {
                        quick("7 days", days: 7)
                        quick("30 days", days: 30)
                        quick("1 year", days: 365)
                    }
                }
                Section {
                    DatePicker("From", selection: $from, displayedComponents: .date)
                    DatePicker("To", selection: $to, displayedComponents: .date)
                }
                if search.interaction.hasActiveDateRange {
                    Section {
                        Button("Clear Dates", role: .destructive) {
                            search.interaction.clearDateRange()
                            dismiss()
                        }
                    }
                }
            }
            .navigationTitle("Choose Dates")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) { Button("Cancel") { dismiss() } }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Apply") { apply(min(from, to), max(from, to)) }
                }
            }
            .onAppear {
                if let earliest = search.interaction.earliestMatchingArchiveRecordTimeInclusive { from = earliest }
                if let latest = search.interaction.latestMatchingArchiveRecordTimeInclusive { to = latest }
            }
        }
        #if !targetEnvironment(macCatalyst)
        .presentationDetents([.medium, .large])
        #endif
    }

    private func quick(_ title: String, days: Int) -> some View {
        Button(title) {
            apply(Calendar.current.date(byAdding: .day, value: -(days - 1), to: .now) ?? .now, .now)
        }
        .buttonStyle(.bordered)
        .frame(maxWidth: .infinity)
    }

    private func apply(_ start: Date, _ end: Date) {
        let calendar = Calendar.current
        let first = calendar.startOfDay(for: start)
        let last = ArchiveTimelineTimeAxis.inclusiveEndOfDay(for: end, calendar: calendar)
        search.interaction.changeDateRange(earliestInclusive: first, latestInclusive: max(first, last))
        dismiss()
    }
}

/// The calendar button: red, with the range, while dates are chosen.
struct ArchiveDateButton: View {
    let search: ArchiveSearch
    @Binding var isPresented: Bool

    var body: some View {
        Button { isPresented = true } label: {
            Label(search.dateRangeLabel ?? "Dates", systemImage: "calendar")
        }
        .tint(search.interaction.hasActiveDateRange ? TrawlDesign.Colors.matchRed : nil)
        .accessibilityLabel(search.dateRangeLabel.map { "Dates: \($0)" } ?? "Choose dates")
    }
}
