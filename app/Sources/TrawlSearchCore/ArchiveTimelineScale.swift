import Foundation
import TrawlClient

public struct ArchiveTimelineAxisTick: Sendable, Equatable, Identifiable {
  public let id: String
  public let label: String
  public let normalizedPosition: Double
  public let isToday: Bool

  public init(id: String, label: String, normalizedPosition: Double, isToday: Bool = false) {
    self.id = id
    self.label = label
    self.normalizedPosition = normalizedPosition
    self.isToday = isToday
  }
}

public enum ArchiveTimelineIntensityScale {
  public static let perRowPowerExponent: Double = 0.65

  /// Per-row power-scaled height fraction in [0, 1] with a 0% floor so every
  /// app uses its full vertical lane height to show bursts while quiet early
  /// periods stay faintly legible. Empty buckets always return 0.
  public static func heightFraction(
    forRecordCount count: UInt64,
    rowMaximumRecordCount rowMax: UInt64
  ) -> Double {
    guard count > 0, rowMax > 0 else { return 0 }
    let ratio = min(1.0, Double(count) / Double(rowMax))
    return pow(ratio, perRowPowerExponent)
  }
}

public struct ArchiveTimelineTimeAxis: Sendable, Equatable {
  public let referenceDate: Date
  public let earliestAxisDate: Date

  /// Earliest year plotted on the primary sqrt-recency span so extreme
  /// historical timestamps cannot compress decades of archive history into a
  /// few pixels. Older dated records still plot visibly at normalizedPosition 0.
  public static let primaryAxisMinimumYear = 1990

  public init(
    referenceDate: Date = Date(),
    earliestDatedRecordTime: Date?
  ) {
    self.referenceDate = referenceDate
    var utcCalendar = Calendar(identifier: .gregorian)
    utcCalendar.timeZone = TimeZone(secondsFromGMT: 0) ?? .gmt

    let oneYearBeforeReference =
      utcCalendar.date(byAdding: .year, value: -1, to: referenceDate)
      ?? referenceDate.addingTimeInterval(-365 * 86_400)
    let axisFloor =
      utcCalendar.date(from: DateComponents(year: Self.primaryAxisMinimumYear, month: 1, day: 1))
      ?? Date(timeIntervalSince1970: 631_152_000)

    if let earliest = earliestDatedRecordTime, earliest < oneYearBeforeReference {
      self.earliestAxisDate = max(earliest, axisFloor)
    } else {
      self.earliestAxisDate = oneYearBeforeReference
    }
  }

  public static func build(
    from histories: [ArchiveWeeklyHistory],
    referenceDate: Date = Date()
  ) -> ArchiveTimelineTimeAxis {
    var utcCalendar = Calendar(identifier: .gregorian)
    utcCalendar.timeZone = TimeZone(secondsFromGMT: 0) ?? .gmt
    let axisFloor =
      utcCalendar.date(from: DateComponents(year: Self.primaryAxisMinimumYear, month: 1, day: 1))
      ?? Date(timeIntervalSince1970: 631_152_000)

    var countsByWeek: [Date: UInt64] = [:]
    for history in histories {
      for bucket in history.weeklyRecordCountsInChronologicalOrder where bucket.recordCount > 0 {
        let weekStart = bucket.utcWeekStartTime
        if weekStart.timeIntervalSinceReferenceDate >= axisFloor.timeIntervalSinceReferenceDate,
          weekStart.timeIntervalSinceReferenceDate <= referenceDate.timeIntervalSinceReferenceDate
        {
          countsByWeek[weekStart, default: 0] &+= bucket.recordCount
        }
      }
    }

    let sortedPastWeeks = countsByWeek.keys.sorted()
    // Start the primary axis at the earliest week with real archive density
    // (>= 3 records) so isolated stray early timestamps do not leave a wide
    // blank margin on the left while still plotting at normalizedPosition 0.
    let earliestDenseWeek =
      sortedPastWeeks.first(where: { (countsByWeek[$0] ?? 0) >= 3 })
      ?? sortedPastWeeks.first

    return ArchiveTimelineTimeAxis(
      referenceDate: referenceDate,
      earliestDatedRecordTime: earliestDenseWeek
    )
  }

  public var datedSpanSeconds: TimeInterval {
    max(referenceDate.timeIntervalSince(earliestAxisDate), 30 * 86_400)
  }

  /// Maps a date on or before `referenceDate` into [0, 1] using square-root
  /// recency so recent years breathe while decades of history stay readable.
  public func datedNormalizedPosition(for date: Date) -> Double {
    if date.timeIntervalSinceReferenceDate >= referenceDate.timeIntervalSinceReferenceDate {
      return 1.0
    }
    let ageSeconds = referenceDate.timeIntervalSince(date)
    let ageFraction = min(max(ageSeconds / datedSpanSeconds, 0.0), 1.0)
    return 1.0 - sqrt(ageFraction)
  }

  public func date(forDatedNormalizedPosition position: Double) -> Date {
    let clamped = min(max(position, 0.0), 1.0)
    let ageFraction = (1.0 - clamped) * (1.0 - clamped)
    return referenceDate.addingTimeInterval(-ageFraction * datedSpanSeconds)
  }

  public static func inclusiveEndOfDay(
    for date: Date,
    calendar: Calendar = .current
  ) -> Date {
    let dayStart = calendar.startOfDay(for: date)
    let nextDay =
      calendar.date(byAdding: .day, value: 1, to: dayStart)
      ?? dayStart.addingTimeInterval(86_400)
    return max(dayStart, nextDay.addingTimeInterval(-0.001))
  }

  /// The Monday to Sunday that a weekly count covers, as whole days on this Mac.
  /// Weekly counts begin at Monday midnight in UTC.
  public static func inclusiveCalendarDayRange(
    ofWeekStartingAt utcWeekStart: Date
  ) -> (earliestInclusive: Date, latestInclusive: Date) {
    var utcCalendar = Calendar(identifier: .gregorian)
    utcCalendar.timeZone = .gmt
    let calendar = Calendar(identifier: .gregorian)
    let monday =
      calendar.date(from: utcCalendar.dateComponents([.year, .month, .day], from: utcWeekStart))
      ?? utcWeekStart
    let sunday = calendar.date(byAdding: .day, value: 6, to: monday) ?? monday
    return (monday, inclusiveEndOfDay(for: sunday, calendar: calendar))
  }

  public func inclusiveCalendarDayRange(
    fromNormalizedPosition startPosition: Double,
    toNormalizedPosition endPosition: Double,
    calendar: Calendar = .current
  ) -> (earliestInclusive: Date, latestInclusive: Date) {
    let low = min(startPosition, endPosition)
    let high = max(startPosition, endPosition)
    let rawStart = date(forDatedNormalizedPosition: low)
    let rawEnd = date(forDatedNormalizedPosition: high)
    let startOfFirstDay = calendar.startOfDay(for: rawStart)
    let endOfLastDay = Self.inclusiveEndOfDay(for: rawEnd, calendar: calendar)
    return (startOfFirstDay, max(startOfFirstDay, endOfLastDay))
  }

  public func yearTicks(
    forTrackWidth trackWidth: Double,
    minimumLabelSpacing: Double = 54
  ) -> [ArchiveTimelineAxisTick] {
    guard trackWidth > 40 else { return [] }
    var utcCalendar = Calendar(identifier: .gregorian)
    utcCalendar.timeZone = TimeZone(secondsFromGMT: 0) ?? .gmt

    let startYear = utcCalendar.component(.year, from: earliestAxisDate)
    let endYear = utcCalendar.component(.year, from: referenceDate)

    var ticks: [ArchiveTimelineAxisTick] = [
      ArchiveTimelineAxisTick(id: "today", label: "Today", normalizedPosition: 1.0, isToday: true),
    ]
    var lastAcceptedPixel = trackWidth

    // Walk newest -> oldest so recent years always win priority over crowded
    // older ticks on narrow windows.
    for year in stride(from: endYear, through: startYear, by: -1) {
      guard let janFirst = Self.utcMonthStart(year: year, month: 1),
        janFirst.timeIntervalSinceReferenceDate >= earliestAxisDate.timeIntervalSinceReferenceDate,
        janFirst.timeIntervalSinceReferenceDate <= referenceDate.timeIntervalSinceReferenceDate
      else {
        continue
      }
      let pos = datedNormalizedPosition(for: janFirst)
      let pixel = pos * trackWidth
      if lastAcceptedPixel - pixel >= minimumLabelSpacing, pixel >= 18 {
        ticks.append(
          ArchiveTimelineAxisTick(
            id: "year-\(year)",
            label: String(year),
            normalizedPosition: pos,
            isToday: false
          ))
        lastAcceptedPixel = pixel
      }
    }
    return ticks.sorted { $0.normalizedPosition < $1.normalizedPosition }
  }

  public static func utcMonthStart(year: Int, month: Int) -> Date? {
    guard year > 0, (1...12).contains(month) else { return nil }
    var utcCalendar = Calendar(identifier: .gregorian)
    utcCalendar.timeZone = TimeZone(secondsFromGMT: 0) ?? .gmt
    return utcCalendar.date(from: DateComponents(year: year, month: month, day: 1))
  }
}

public enum ArchiveTimelineDateRangeFormatting {
  public static func label(
    earliestInclusive: Date?,
    latestInclusive: Date?,
    calendar: Calendar = .current,
    locale: Locale = .current
  ) -> String? {
    switch (earliestInclusive, latestInclusive) {
    case (nil, nil):
      return nil
    case (let start?, nil):
      return "From \(formatDay(start, includeYear: true, locale: locale))"
    case (nil, let end?):
      return "Up to \(formatDay(end, includeYear: true, locale: locale))"
    case (let start?, let end?):
      if calendar.isDate(start, inSameDayAs: end) {
        return formatDay(start, includeYear: true, locale: locale)
      }
      let sameYear = calendar.component(.year, from: start) == calendar.component(.year, from: end)
      let startText = formatDay(start, includeYear: !sameYear, locale: locale)
      let endText = formatDay(end, includeYear: true, locale: locale)
      return "\(startText) – \(endText)"
    }
  }

  private static func formatDay(_ date: Date, includeYear: Bool, locale: Locale) -> String {
    if includeYear {
      return date.formatted(.dateTime.day().month(.abbreviated).year().locale(locale))
    }
    return date.formatted(.dateTime.day().month(.abbreviated).locale(locale))
  }
}
