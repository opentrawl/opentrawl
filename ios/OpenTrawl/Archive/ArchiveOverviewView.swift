import OpenTrawlMobileCore
import SwiftUI
import TrawlClient
import TrawlSearchCore

struct ArchiveOverviewView: View {
    let store: MobileAppStore
    let onBrowse: (ArchiveBrowse) -> Void

    @State private var span = ChartSpan.all
    @State private var scrub: Scrub?

    private var apps: [HomeArchiveSourceSummary] { store.homeSources }
    private var datedApps: [HomeArchiveSourceSummary] { apps.filter(\.isDated) }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: TrawlDesign.Space.lg) {
                hub
                if let note = attentionNote {
                    Label(note, systemImage: "exclamationmark.triangle.fill")
                        .font(TrawlDesign.Typography.meta)
                        .foregroundStyle(TrawlDesign.Colors.warningAmberText)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(12)
                        .background(TrawlDesign.Colors.warningAmber.opacity(0.12), in: TrawlDesign.Shape.surface)
                }
                weekly
            }
            .padding(.horizontal, 16)
            .padding(.vertical, 12)
        }
        .background(Color(uiColor: .systemGroupedBackground))
    }

    private var totalItems: UInt64 { datedApps.reduce(0) { $0 + $1.itemCount } }

    private var freshness: String {
        guard let latest = apps.compactMap(\.lastUpdateTime).max() else { return "Archive connected" }
        return "Updated " + latest.formatted(.relative(presentation: .named))
    }

    private var hub: some View {
        VStack(spacing: 5) {
            Image("BrandMark").resizable().scaledToFit().frame(width: 40, height: 40).padding(.bottom, 3)
                .accessibilityHidden(true)
            HStack(spacing: 6) {
                Text(store.homeHostName).font(TrawlDesign.Typography.pageTitle).lineLimit(1)
                TrawlBadge(text: "Connected", tint: TrawlDesign.Colors.selectBlue)
            }
            if totalItems > 0 {
                Text("\(totalItems.formatted()) items in \(apps.filter { $0.itemCount > 0 }.count) apps")
                    .font(TrawlDesign.Typography.monoSmall.weight(.medium))
            }
            Text(freshness).font(TrawlDesign.Typography.meta).foregroundStyle(.secondary)
        }
        .frame(maxWidth: .infinity)
        .padding(.vertical, 16)
        .padding(.horizontal, 14)
        .background(TrawlDesign.Colors.surface, in: TrawlDesign.Shape.surface)
        .overlay(TrawlDesign.Shape.surface.strokeBorder(TrawlDesign.Colors.hairline, lineWidth: 1))
        .shadow(color: .black.opacity(0.07), radius: 10, y: 3)
        .accessibilityElement(children: .combine)
    }

    private var attentionNote: String? {
        var lines: [String] = []
        if let error = store.homeStatusError { lines.append("Showing earlier figures. \(error)") }
        for failure in store.homeStatus?.operationFailures ?? [] {
            lines.append("\(failure.registeredTrawlerDisplayName.isEmpty ? "An app" : failure.registeredTrawlerDisplayName): \(failure.failureMessage)")
        }
        return lines.isEmpty ? nil : lines.joined(separator: "\n")
    }

    private static let labelWidth: CGFloat = 112
    private static let countWidth: CGFloat = 62
    private static let laneHeight: CGFloat = 34

    private var axis: ArchiveTimelineTimeAxis {
        let now = Date.now
        switch span {
        case .oneYear:
            return ArchiveTimelineTimeAxis(referenceDate: now, earliestDatedRecordTime: Calendar.current.date(byAdding: .year, value: -1, to: now))
        case .fiveYears:
            return ArchiveTimelineTimeAxis(referenceDate: now, earliestDatedRecordTime: Calendar.current.date(byAdding: .year, value: -5, to: now))
        case .all:
            return ArchiveTimelineTimeAxis.build(from: datedApps.compactMap(\.weeklyHistory), referenceDate: now)
        }
    }

    private var weekly: some View {
        let axis = axis
        return VStack(spacing: 0) {
            VStack(alignment: .leading, spacing: 6) {
                HStack {
                    Text("Items per week").font(TrawlDesign.Typography.itemTitle)
                    Spacer(minLength: TrawlDesign.Space.sm)
                    Picker("Time range", selection: $span) {
                        ForEach(ChartSpan.allCases) { Text($0.label).tag($0) }
                    }
                    .pickerStyle(.segmented)
                    .labelsHidden()
                    .frame(width: 132)
                }
                Group {
                    if let scrub {
                        Text(scrub.summary).foregroundStyle(TrawlDesign.Colors.matchRed).font(TrawlDesign.Typography.monoSmall)
                    } else {
                        Text("Tap a week, or touch and hold, then slide, to pick dates.").foregroundStyle(.secondary)
                    }
                }
                .font(TrawlDesign.Typography.meta)
                .lineLimit(1)
                .minimumScaleFactor(0.8)
            }
            .padding(.horizontal, 12)
            .padding(.vertical, 10)

            Divider()

            HStack(spacing: 0) {
                Text("App").frame(width: Self.labelWidth, alignment: .leading)
                GeometryReader { proxy in
                    ForEach(axis.yearTicks(forTrackWidth: Double(proxy.size.width), minimumLabelSpacing: 40)) { tick in
                        Text(tick.label)
                            .font(TrawlDesign.Typography.smallNumber)
                            .fontWeight(tick.isToday ? .semibold : .regular)
                            .foregroundStyle(tick.isToday ? .primary : .secondary)
                            .fixedSize()
                            .position(
                                x: min(max(CGFloat(tick.normalizedPosition) * proxy.size.width, 14), max(14, proxy.size.width - 16)),
                                y: proxy.size.height / 2
                            )
                    }
                }
                .frame(height: 18)
                Text("All time").frame(width: Self.countWidth, alignment: .trailing)
            }
            .font(TrawlDesign.Typography.smallLabel)
            .foregroundStyle(.secondary)
            .padding(.horizontal, 12)
            .padding(.vertical, 6)

            Divider()

            ForEach(Array(apps.enumerated()), id: \.element.id) { index, app in
                row(app, axis: axis)
                if index < apps.count - 1 { Divider().padding(.leading, 12) }
            }

            Divider()

            HStack {
                if apps.contains(where: { !$0.isDated }) {
                    Text("Contacts have no dates.").font(TrawlDesign.Typography.meta).foregroundStyle(.secondary)
                }
                Spacer()
                Button("Show Recent Items") { onBrowse(ArchiveBrowse()) }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
            }
            .padding(.horizontal, 12)
            .padding(.vertical, 8)
        }
        .background(TrawlDesign.Colors.surface, in: TrawlDesign.Shape.surface)
        .overlay(TrawlDesign.Shape.surface.strokeBorder(TrawlDesign.Colors.hairline, lineWidth: 1))
    }

    private func row(_ app: HomeArchiveSourceSummary, axis: ArchiveTimelineTimeAxis) -> some View {
        let branding = ArchiveAppBranding(source: app)
        let buckets = app.weeklyHistory?.weeklyRecordCountsInChronologicalOrder ?? []
        let isScrubbed = scrub?.app == app.id
        return HStack(spacing: 0) {
            Button { onBrowse(ArchiveBrowse(app: app.id)) } label: {
                HStack(spacing: TrawlDesign.Space.sm) {
                    ArchiveAppIcon(branding: branding, size: 20)
                    Text(app.displayName).font(TrawlDesign.Typography.body).foregroundStyle(.primary).lineLimit(1).minimumScaleFactor(0.85)
                    Spacer(minLength: 0)
                }
                .frame(width: Self.labelWidth, alignment: .leading)
                .frame(maxHeight: .infinity)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("\(app.displayName), \(app.itemCount.formatted()) items")

            GeometryReader { proxy in
                let width = max(proxy.size.width, 1)
                ZStack(alignment: .leading) {
                    if app.isDated {
                        Canvas { context, size in
                            Self.drawCurve(in: &context, size: size, buckets: buckets, axis: axis, color: branding.laneColor, highlighted: isScrubbed)
                        }
                    }
                    if let scrub, scrub.app == app.id {
                        let low = min(scrub.start, scrub.current), high = max(scrub.start, scrub.current)
                        Rectangle()
                            .fill(TrawlDesign.Colors.matchRed.opacity(0.18))
                            .frame(width: max(3, (high - low) * width))
                            .offset(x: low * width)
                    }
                }
                .contentShape(Rectangle())
                .onTapGesture { location in
                    guard app.isDated else { onBrowse(ArchiveBrowse(app: app.id)); return }
                    let week = week(at: location.x / width, buckets: buckets, axis: axis)
                    onBrowse(ArchiveBrowse(app: app.id, earliest: week, latest: min(week.addingTimeInterval(7 * 86_400 - 1), .now)))
                }
                .gesture(app.isDated ? scrubGesture(app, width: width, buckets: buckets, axis: axis) : nil)
            }
            .frame(height: Self.laneHeight)
            .accessibilityHidden(true)

            Text(app.itemCount.formatted())
                .font(TrawlDesign.Typography.smallNumber)
                .foregroundStyle(.secondary)
                .lineLimit(1)
                .minimumScaleFactor(0.7)
                .frame(width: Self.countWidth, alignment: .trailing)
                .accessibilityHidden(true)
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 5)
        .background(isScrubbed ? TrawlDesign.Colors.matchRed.opacity(0.05) : .clear)
    }

    private func scrubGesture(_ app: HomeArchiveSourceSummary, width: CGFloat, buckets: [ArchiveWeeklyRecordCount], axis: ArchiveTimelineTimeAxis) -> some Gesture {
        LongPressGesture(minimumDuration: 0.3)
            .sequenced(before: DragGesture(minimumDistance: 0))
            .onChanged { value in
                guard case let .second(true, drag?) = value else { return }
                let start = min(max(drag.startLocation.x / width, 0), 1)
                let current = min(max(drag.location.x / width, 0), 1)
                scrub = Scrub(
                    app: app.id,
                    name: app.displayName,
                    start: start,
                    current: current,
                    axis: axis,
                    count: Self.count(between: start, and: current, buckets: buckets, axis: axis)
                )
            }
            .onEnded { _ in
                guard let scrub, scrub.app == app.id else { return }
                self.scrub = nil
                let range = axis.inclusiveCalendarDayRange(fromNormalizedPosition: Double(scrub.start), toNormalizedPosition: Double(scrub.current))
                onBrowse(ArchiveBrowse(app: app.id, earliest: range.earliestInclusive, latest: range.latestInclusive))
            }
    }

    private func week(at fraction: CGFloat, buckets: [ArchiveWeeklyRecordCount], axis: ArchiveTimelineTimeAxis) -> Date {
        let date = axis.date(forDatedNormalizedPosition: Double(min(max(fraction, 0), 1)))
        let nearest = buckets.min {
            abs($0.utcWeekStartTime.addingTimeInterval(3.5 * 86_400).timeIntervalSince(date))
                < abs($1.utcWeekStartTime.addingTimeInterval(3.5 * 86_400).timeIntervalSince(date))
        }
        if let nearest, abs(nearest.utcWeekStartTime.addingTimeInterval(3.5 * 86_400).timeIntervalSince(date)) <= 14 * 86_400 {
            return nearest.utcWeekStartTime
        }
        var utcCalendar = Calendar(identifier: .iso8601)
        utcCalendar.timeZone = .gmt
        let components = utcCalendar.dateComponents([.yearForWeekOfYear, .weekOfYear], from: date)
        return utcCalendar.date(from: components) ?? date
    }

    private static func count(between a: CGFloat, and b: CGFloat, buckets: [ArchiveWeeklyRecordCount], axis: ArchiveTimelineTimeAxis) -> UInt64 {
        let from = axis.date(forDatedNormalizedPosition: Double(min(a, b))).timeIntervalSinceReferenceDate
        let to = axis.date(forDatedNormalizedPosition: Double(max(a, b))).timeIntervalSinceReferenceDate
        return buckets.filter {
            $0.utcWeekStartTime.addingTimeInterval(7 * 86_400).timeIntervalSinceReferenceDate >= from
                && $0.utcWeekStartTime.timeIntervalSinceReferenceDate <= to
        }
        .reduce(0) { $0 + $1.recordCount }
    }

    private static func drawCurve(
        in context: inout GraphicsContext,
        size: CGSize,
        buckets: [ArchiveWeeklyRecordCount],
        axis: ArchiveTimelineTimeAxis,
        color: Color,
        highlighted: Bool
    ) {
        let baselineY = size.height - 2
        var baseline = Path()
        baseline.move(to: CGPoint(x: 0, y: baselineY))
        baseline.addLine(to: CGPoint(x: size.width, y: baselineY))
        context.stroke(baseline, with: .color(Color(uiColor: .separator).opacity(0.55)), lineWidth: 0.75)

        let earliestTime = axis.earliestAxisDate.timeIntervalSinceReferenceDate
        let referenceTime = axis.referenceDate.timeIntervalSinceReferenceDate
        let visible = buckets.filter {
            let timestamp = $0.utcWeekStartTime.timeIntervalSinceReferenceDate
            return timestamp >= earliestTime && timestamp <= referenceTime
        }
        guard let rowMax = visible.map(\.recordCount).max(), rowMax > 0 else { return }
        let usableHeight = max(size.height - 5, 4)

        var stroke = Path()
        var fill = Path()
        var previousWeek: Date?
        var previousX: CGFloat = 0
        for bucket in visible {
            let x = CGFloat(axis.datedNormalizedPosition(for: bucket.utcWeekStartTime)) * size.width
            let fraction = ArchiveTimelineIntensityScale.heightFraction(forRecordCount: bucket.recordCount, rowMaximumRecordCount: rowMax)
            let point = CGPoint(x: x, y: bucket.recordCount > 0 ? baselineY - max(1.5, CGFloat(fraction) * usableHeight) : baselineY)
            if let previousWeek {
                if bucket.utcWeekStartTime.timeIntervalSince(previousWeek) > 21 * 86_400 {
                    let drop = min(x, previousX + 2), rise = max(drop, x - 2)
                    stroke.addLine(to: CGPoint(x: drop, y: baselineY))
                    stroke.addLine(to: CGPoint(x: rise, y: baselineY))
                    fill.addLine(to: CGPoint(x: drop, y: baselineY))
                    fill.addLine(to: CGPoint(x: rise, y: baselineY))
                }
                stroke.addLine(to: point)
                fill.addLine(to: point)
            } else {
                stroke.move(to: point)
                fill.move(to: CGPoint(x: x, y: baselineY))
                fill.addLine(to: point)
            }
            previousWeek = bucket.utcWeekStartTime
            previousX = x
        }
        fill.addLine(to: CGPoint(x: previousX, y: baselineY))
        fill.closeSubpath()
        context.fill(fill, with: .color(color.opacity(highlighted ? 0.24 : 0.16)))
        context.stroke(
            stroke,
            with: .color(color.opacity(highlighted ? 0.95 : 0.80)),
            style: StrokeStyle(lineWidth: highlighted ? 1.8 : 1.35, lineJoin: .round)
        )
    }

    private enum ChartSpan: String, CaseIterable, Identifiable {
        case oneYear, fiveYears, all
        var id: String { rawValue }
        var label: String {
            switch self {
            case .oneYear: "1Y"
            case .fiveYears: "5Y"
            case .all: "All"
            }
        }
    }

    private struct Scrub: Equatable {
        let app: RegisteredTrawlerIdentity
        let name: String
        let start: CGFloat
        let current: CGFloat
        let axis: ArchiveTimelineTimeAxis
        let count: UInt64

        var summary: String {
            let range = axis.inclusiveCalendarDayRange(fromNormalizedPosition: Double(start), toNormalizedPosition: Double(current))
            let label = ArchiveTimelineDateRangeFormatting.label(earliestInclusive: range.earliestInclusive, latestInclusive: range.latestInclusive) ?? ""
            return "\(name) · \(label) · \(count.formatted()) \(count == 1 ? "item" : "items")"
        }
    }
}
