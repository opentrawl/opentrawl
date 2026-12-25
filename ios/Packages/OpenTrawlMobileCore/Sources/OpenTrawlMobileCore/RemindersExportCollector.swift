import CryptoKit
import Foundation
import SwiftProtobuf
import TrawlClient

#if canImport(EventKit) && os(iOS)
@preconcurrency import EventKit

public struct CollectedRemindersSnapshot: Sendable {
    public let batch: Trawl_Reminders_RemindersExportBatch
    public let itemCount: Int
    public let snapshotHash: String
    public let externalIdentifiers: [String]
}

/// Reads Apple Reminders lists and items from iOS EventKit and emits canonical
/// `RemindersExportBatch` protobufs using `calendarItemExternalIdentifier` so
/// iPhone and Mac SQLite archives deduplicate cleanly onto the same schema.
public final class RemindersExportCollector: @unchecked Sendable {
    private static let lastSnapshotHashKey = "OpenTrawlRemindersLastSnapshotHash"
    private static let knownExternalIDsKey = "OpenTrawlRemindersKnownExternalIDs"

    private let eventStore: EKEventStore
    private let defaults: UserDefaults

    public init(
        eventStore: EKEventStore = EKEventStore(),
        defaults: UserDefaults = .standard
    ) {
        self.eventStore = eventStore
        self.defaults = defaults
    }

    public var isAuthorized: Bool {
        EKEventStore.authorizationStatus(for: .reminder) == .fullAccess
    }

    public func requestAuthorization() async throws -> Bool {
        try await eventStore.requestFullAccessToReminders()
    }

    /// Collects all Reminders lists and items (completed + incomplete). Returns
    /// `nil` when `force == false` and the deterministic snapshot hash matches
    /// the previous committed snapshot. Throws if EventKit returns a `nil`
    /// fetch so transient failures can never compute mass deletions.
    public func collectSnapshotBatch(
        deviceName: String,
        force: Bool = false
    ) async throws -> CollectedRemindersSnapshot? {
        if !isAuthorized {
            let granted = try await requestAuthorization()
            guard granted else {
                throw NSError(
                    domain: "org.opentrawl.reminders",
                    code: 1,
                    userInfo: [NSLocalizedDescriptionKey: "Full access to Apple Reminders was not granted."]
                )
            }
        }

        let calendars = eventStore.calendars(for: .reminder)
        let predicate = eventStore.predicateForReminders(in: calendars)

        var protoLists: [Trawl_Reminders_ReminderList] = []
        protoLists.reserveCapacity(calendars.count)
        for calendar in calendars {
            var item = Trawl_Reminders_ReminderList()
            item.externalIdentifier = calendar.calendarIdentifier
            item.title = calendar.title
            item.accountName = calendar.source.title
            item.sourceOrigin = .iosEventkit
            protoLists.append(item)
        }
        protoLists.sort { $0.externalIdentifier < $1.externalIdentifier }

        let fetchedResult: ([Trawl_Reminders_ReminderItem], Set<String>)? = await withCheckedContinuation { continuation in
            eventStore.fetchReminders(matching: predicate) { fetched in
                guard let reminders = fetched else {
                    continuation.resume(returning: nil)
                    return
                }
                var mapped: [Trawl_Reminders_ReminderItem] = []
                mapped.reserveCapacity(reminders.count)
                var ids = Set<String>()
                for reminder in reminders {
                    let extID = reminder.calendarItemExternalIdentifier
                        ?? reminder.calendarItemIdentifier
                    guard !extID.isEmpty else { continue }
                    ids.insert(extID)

                    var item = Trawl_Reminders_ReminderItem()
                    item.externalIdentifier = extID
                    item.listExternalIdentifier = reminder.calendar.calendarIdentifier
                    item.listTitle = reminder.calendar.title
                    item.title = reminder.title ?? ""
                    item.notes = reminder.notes ?? ""
                    item.completed = reminder.isCompleted
                    if let completionDate = reminder.completionDate {
                        item.completedAt = Google_Protobuf_Timestamp(date: completionDate)
                    }
                    if let creationDate = reminder.creationDate {
                        item.createdAt = Google_Protobuf_Timestamp(date: creationDate)
                    }
                    if let lastModified = reminder.lastModifiedDate {
                        item.lastModifiedAt = Google_Protobuf_Timestamp(date: lastModified)
                    }
                    if let dueComponents = reminder.dueDateComponents,
                       let dueDate = Calendar.current.date(from: dueComponents) {
                        item.dueAt = Google_Protobuf_Timestamp(date: dueDate)
                        item.allDay = (dueComponents.hour == nil && dueComponents.minute == nil)
                        if let tz = dueComponents.timeZone {
                            item.timeZone = tz.identifier
                            item.utcOffsetSeconds = Int32(tz.secondsFromGMT(for: dueDate))
                        } else {
                            item.timeZone = TimeZone.current.identifier
                            item.utcOffsetSeconds = Int32(TimeZone.current.secondsFromGMT(for: dueDate))
                        }
                    }
                    if let startComponents = reminder.startDateComponents,
                       let startDate = Calendar.current.date(from: startComponents) {
                        item.startAt = Google_Protobuf_Timestamp(date: startDate)
                    }
                    item.priority = Int32(reminder.priority)
                    if let url = reminder.url {
                        item.url = url.absoluteString
                    }
                    item.sourceOrigin = .iosEventkit
                    mapped.append(item)
                }
                mapped.sort { $0.externalIdentifier < $1.externalIdentifier }
                continuation.resume(returning: (mapped, ids))
            }
        }

        guard let (protoReminders, currentExternalIDs) = fetchedResult else {
            throw NSError(
                domain: "org.opentrawl.reminders",
                code: 2,
                userInfo: [NSLocalizedDescriptionKey: "EventKit returned no Reminders snapshot; skipping sync to avoid false deletions."]
            )
        }

        let previousExternalIDs = Set(defaults.stringArray(forKey: Self.knownExternalIDsKey) ?? [])
        let deletedExternalIDs = previousExternalIDs.subtracting(currentExternalIDs).sorted()

        var hashBatch = Trawl_Reminders_RemindersExportBatch()
        hashBatch.lists = protoLists
        hashBatch.reminders = protoReminders
        hashBatch.deletedExternalIdentifiers = deletedExternalIDs
        var encodingOptions = BinaryEncodingOptions()
        encodingOptions.useDeterministicOrdering = true
        let canonicalBytes = try hashBatch.serializedData(options: encodingOptions)
        let snapshotHash = SHA256.hash(data: canonicalBytes).map { String(format: "%02x", $0) }.joined()

        if !force, defaults.string(forKey: Self.lastSnapshotHashKey) == snapshotHash {
            return nil
        }

        let now = Date()
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(secondsFromGMT: 0)
        formatter.dateFormat = "yyyyMMdd'T'HHmmss'Z'"

        var batch = hashBatch
        batch.clientBatchIdentifier = "reminders-\(formatter.string(from: now))-\(snapshotHash.prefix(8))"
        batch.deviceName = deviceName
        batch.exportedAt = Google_Protobuf_Timestamp(date: now)

        return CollectedRemindersSnapshot(
            batch: batch,
            itemCount: protoReminders.count + protoLists.count,
            snapshotHash: snapshotHash,
            externalIdentifiers: Array(currentExternalIDs)
        )
    }

    /// Commits snapshot tracking only AFTER the batch has been durably written
    /// to the outbox so a failed enqueue never skips retries.
    public func commitSnapshotState(_ snapshot: CollectedRemindersSnapshot) {
        defaults.set(snapshot.snapshotHash, forKey: Self.lastSnapshotHashKey)
        defaults.set(snapshot.externalIdentifiers, forKey: Self.knownExternalIDsKey)
    }
}
#endif
