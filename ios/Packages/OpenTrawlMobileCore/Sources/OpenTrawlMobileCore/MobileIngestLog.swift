import Foundation
import OSLog
import SQLite3
import SwiftProtobuf
import TrawlClient

private enum MobileLogError: LocalizedError {
    case differentArchive

    var errorDescription: String? {
        "This queue belongs to a different archive. Reconnect to the previous archive to finish uploading."
    }
}

struct MobileLogCursor: Sendable {
    let archive: String?
    let writerID: String
    let live: UInt64
    let historical: UInt64
}

struct MobileDeliveryTotals: Sendable {
    let pendingBatches: Int
    let pendingItems: Int
    let uploadedBatches: Int
    let uploadedItems: Int
    let workouts: Int
    let sleepSessions: Int
    let electrocardiograms: Int
    let lastUpload: Date?
    let failure: String?
    let denied: Bool
}

struct PendingMobileUpload: Sendable {
    let fileURL: URL
    let writerID: String
    let sequenceNumber: UInt64
    let batchIdentifier: String
}

/// Each source has its own queue. SQLite serialises the app, Shortcuts and
/// extension. A published file is immutable until its receipt commits.
struct MobileIngestLog: Sendable {
    static let maximumHealthBatchRecordCount = 4_000
    static let maximumHealthBatchByteCount = 3_500_000

    let source: MobileIngestSource
    let rootDirectory: URL?

    init(source: MobileIngestSource, rootDirectory: URL? = nil) {
        self.source = source
        self.rootDirectory = rootDirectory
    }

    static func healthRecordCount(in batch: Trawl_Health_HealthKitExportBatch) -> Int {
        batch.samples.count + batch.workouts.count + batch.sleepSessions.count
            + batch.dailyMetrics.count + batch.activitySummaries.count + batch.electrocardiograms.count
            + batch.correlations.count + batch.audiograms.count + batch.clinicalRecords.count
            + batch.deletedHealthkitSampleUuids.count
    }

    private func open() throws -> MobileLogDatabase {
        let directory = try rootDirectory ?? OpenTrawlSharedContainer.outboxRootDirectory(for: source)
        return try MobileLogDatabase(directory: directory)
    }

    func cursor() throws -> MobileLogCursor { try open().cursor() }

    func writerID(boundTo archive: URL) throws -> String {
        let database = try open()
        return try database.transaction {
            try database.bind(to: archive)
            return try database.cursor().writerID
        }
    }

    func progress(using transport: any RemoteArchiveHomeTransport) async throws -> Trawl_App_MobileLogProgress {
        let cursor = try cursor()
        guard cursor.archive == nil || cursor.archive == transport.endpointConfiguration.serverBaseURL.absoluteString else {
            throw MobileLogError.differentArchive
        }
        var total = Trawl_App_MobileLogProgress()
        total.writerID = cursor.writerID
        for historical in [false, true] where (historical ? cursor.historical : cursor.live) > 0 {
            let progress = try await transport.mobileLogProgress(
                source: source, writerID: cursor.writerID, historical: historical
            )
            guard progress.writerID == cursor.writerID, progress.historical == historical,
                  progress.indexed <= progress.applied, progress.applied <= progress.received,
                  progress.received <= UInt64(Int.max) - total.received else {
                throw TrawlClientError.invalidProtobuf
            }
            total.received += progress.received
            total.applied += progress.applied
            total.indexed += progress.indexed
        }
        return total
    }

    func append<Batch: MobileIngestBatch>(
        _ original: Batch, itemCount: Int, historical: Bool = false
    ) throws {
        guard source == Batch.ingestSource, !original.clientBatchIdentifier.isEmpty else {
            throw TrawlClientError.invalidProtobuf
        }
        let archive = OpenTrawlSharedContainer.pairedArchiveURL()
        let database = try open()
        try database.transaction {
            // The extension only appends. It cannot change the app's chosen
            // destination or reset its writer while provisioning is offline.
            if !OpenTrawlSharedContainer.inShareExtension { try database.bind(to: archive) }
            try database.publish(original, itemCount: itemCount, historical: historical)
        }
    }

    func saveLocationObservations(_ observations: Trawl_Location_LocationExportBatch) throws {
        guard source == .location else { throw TrawlClientError.invalidProtobuf }
        // Capture works without a connection or a writer position. Remember
        // the intended destination so a later pairing cannot redirect this row.
        try open().saveLocationObservations(observations, archive: OpenTrawlSharedContainer.pairedArchiveURL())
    }

    // Mark the current tail, even when another upload is outstanding. A
    // receipt may drain through this fix, never through an incidental new one.
    func requestLocationFlush() throws {
        guard source == .location else { return }
        try open().execute("""
            UPDATE location_observations SET flush_through=1
            WHERE id=(SELECT max(id) FROM location_observations)
            """)
    }

    func stageHealthExportBatch(
        _ batch: Trawl_Health_HealthKitExportBatch,
        historical: Bool,
        readyForUpload: Bool = false
    ) throws -> Int {
        guard source == .health else { throw TrawlClientError.invalidProtobuf }
        return try open().stageHealthExportBatch(
            batch,
            historical: historical,
            archive: OpenTrawlSharedContainer.pairedArchiveURL(),
            readyForUpload: readyForUpload
        )
    }

    @discardableResult
    func markStagedHealthExportBatchesReady(historical: Bool? = nil) throws -> Bool {
        guard source == .health else { return false }
        let database = try open()
        let lanes = historical.map { [$0] } ?? [false, true]
        var markedAny = false
        for lane in lanes {
            let flag = lane ? 1 : 0
            if try database.executeUpdatingRowCount("""
                UPDATE staged_health_export_batches SET flush_through = 1
                WHERE flush_through = 0
                  AND id = (SELECT max(id) FROM staged_health_export_batches WHERE historical = \(flag))
                """) > 0 {
                markedAny = true
            }
        }
        return markedAny
    }

    func pendingUpload(historical: Bool, archive: URL) async throws -> PendingMobileUpload? {
        let database = try open()
        do {
            return try database.transaction {
                try database.bind(to: archive)
                if let pending = try database.next(historical: historical) { return pending }
                if source == .location, !historical {
                    return try database.publishLocationObservations(archive: archive)
                }
                if source == .health {
                    return try database.publishStagedHealthExportBatches(historical: historical, archive: archive)
                }
                return nil
            }
        } catch MobileLogError.differentArchive {
            if let head = try database.next(historical: historical) {
                try recordFailure(MobileLogError.differentArchive, historical: historical, batchIdentifier: head.batchIdentifier)
            }
            throw MobileLogError.differentArchive
        }
    }

    func acknowledge(historical: Bool, receipt: any MobileIngestReceipt) throws {
        let batchIdentifier = receipt.batchIdentifier
        let database = try open()
        let file = try database.transaction { () -> URL? in
            // An extension and the app can both receive a receipt for the
            // same head. Only its first confirmation advances this log.
            guard let head = try database.next(historical: historical),
                  head.batchIdentifier == batchIdentifier else { return nil }
            let position = receipt.logPosition
            guard position.writerID == head.writerID, position.sequenceNumber == head.sequenceNumber,
                  position.historical == historical else { throw TrawlClientError.invalidProtobuf }
            // The Health summary counts samples, workouts, sleep and ECGs
            // separately. Its pending count also includes rollups and deletions.
            let uploadedItems: String
            if let health = receipt as? Trawl_Health_HealthKitExportBatchIngestResponse {
                guard health.stagedSampleCount >= 0 else { throw TrawlClientError.invalidProtobuf }
                uploadedItems = "\(health.stagedSampleCount) + p.workouts + p.sleep + p.ecgs"
            } else {
                uploadedItems = "p.items"
            }
            try database.execute("""
                UPDATE writer SET (uploaded_items, workouts, sleep, ecgs, last_upload) = (
                    SELECT writer.uploaded_items + \(uploadedItems), writer.workouts + p.workouts,
                           writer.sleep + p.sleep, writer.ecgs + p.ecgs, unixepoch('subsec')
                    FROM pending p WHERE p.batch_identifier = ?
                )
                """, text: batchIdentifier)
            try database.execute("DELETE FROM pending WHERE batch_identifier = ?", text: batchIdentifier)
            return head.fileURL
        }
        if let file {
            do {
                try FileManager.default.removeItem(at: file)
            } catch {
                // Receipt is already committed. Continue with the next entry.
                Logger.mobileUpload.error("Could not remove acknowledged file: \(error)")
            }
        }
    }

    func recordFailure(_ error: Error, historical: Bool, batchIdentifier: String) throws {
        let denied: Bool
        switch error {
        case TrawlClientError.remoteAccessDenied, TrawlClientError.remoteAuthenticationRequired:
            denied = true
        default:
            denied = false
        }
        let database = try open()
        try database.transaction {
            guard try database.next(historical: historical)?.batchIdentifier == batchIdentifier else { return }
            try database.execute("""
                UPDATE pending SET failure = ?, denied = \(denied)
                WHERE historical = \(historical) AND sequence_number = (
                    SELECT min(sequence_number) FROM pending WHERE historical = \(historical)
                )
                """, text: String(error.localizedDescription.prefix(512)))
        }
    }

    func clearFailureState() throws {
        try open().execute("UPDATE pending SET failure = NULL, denied = 0 WHERE failure IS NOT NULL")
    }

    func summary() throws -> MobileDeliveryTotals {
        let database = try open()
        let paired = OpenTrawlSharedContainer.pairedArchiveURL()?.absoluteString
        let stagedHealth = try source == .health
            ? database.stagedHealthSummary(pairedArchive: paired)
            : (batches: 0, items: 0, archive: nil)
        return try database.read("""
            SELECT count(p.items), coalesce(sum(p.items),0) +
                   (SELECT coalesce(sum(items),0) FROM location_observations),
                   w.live + w.historical - count(p.items),
                   w.uploaded_items, w.workouts, w.sleep, w.ecgs, w.last_upload,
                   max(p.failure), max(p.denied),
                   CASE WHEN count(p.items)>0 THEN w.archive ELSE
                       (SELECT archive FROM location_observations ORDER BY id LIMIT 1) END
            FROM writer w LEFT JOIN pending p ON true
            """) { row in
            let publishedPendingBatches = Int(sqlite3_column_int64(row, 0))
            let pendingBatches = publishedPendingBatches + stagedHealth.batches
            let pendingItems = Int(sqlite3_column_int64(row, 1)) + stagedHealth.items
            let locationOrWriterArchive = sqlite3_column_text(row, 10).map { String(cString: $0) }
            let archive = publishedPendingBatches > 0
                ? locationOrWriterArchive
                : (source == .health ? stagedHealth.archive : locationOrWriterArchive)
            let hasStagedOrPending = pendingBatches > 0 || pendingItems > 0
            let mismatch = (source == .location || source == .health) && hasStagedOrPending
                && archive != nil && paired != nil && archive != paired
            return MobileDeliveryTotals(
                pendingBatches: pendingBatches,
                pendingItems: pendingItems,
                uploadedBatches: Int(sqlite3_column_int64(row, 2)),
                uploadedItems: Int(sqlite3_column_int64(row, 3)),
                workouts: Int(sqlite3_column_int64(row, 4)),
                sleepSessions: Int(sqlite3_column_int64(row, 5)),
                electrocardiograms: Int(sqlite3_column_int64(row, 6)),
                lastUpload: sqlite3_column_type(row, 7) == SQLITE_NULL
                    ? nil : Date(timeIntervalSince1970: sqlite3_column_double(row, 7)),
                failure: mismatch ? MobileLogError.differentArchive.localizedDescription : sqlite3_column_text(row, 8).map { String(cString: $0) },
                denied: sqlite3_column_int(row, 9) != 0
            )
        }
    }
}

private final class MobileLogDatabase {
    private let connection: OpaquePointer
    private let directory: URL

    init(directory: URL) throws {
        self.directory = directory
        let databaseURL = directory.appending(path: "outbox.sqlite")
        if !FileManager.default.fileExists(atPath: databaseURL.path) {
            try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
            #if os(iOS)
            try FileManager.default.setAttributes(
                [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication],
                ofItemAtPath: directory.path
            )
            #endif
            var directory = directory
            var attributes = URLResourceValues()
            attributes.isExcludedFromBackup = true
            try directory.setResourceValues(attributes)
        }
        var database: OpaquePointer?
        guard sqlite3_open(databaseURL.path, &database) == SQLITE_OK, let database else {
            sqlite3_close(database)
            throw CocoaError(.fileWriteUnknown)
        }
        connection = database
        sqlite3_busy_timeout(connection, 5000)
        try execute("PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL;")
        try execute("""
            CREATE TABLE IF NOT EXISTS writer (
                id INTEGER PRIMARY KEY CHECK(id = 1), writer_id TEXT NOT NULL, archive TEXT,
                live INTEGER DEFAULT 0, historical INTEGER DEFAULT 0,
                uploaded_items INTEGER DEFAULT 0, workouts INTEGER DEFAULT 0,
                sleep INTEGER DEFAULT 0, ecgs INTEGER DEFAULT 0, last_upload REAL
            );
            CREATE TABLE IF NOT EXISTS location_observations (
                id INTEGER PRIMARY KEY, payload BLOB NOT NULL, items INTEGER NOT NULL,
                archive TEXT, flush_through INTEGER NOT NULL DEFAULT 0
            );
            CREATE TABLE IF NOT EXISTS staged_health_export_batches (
                id INTEGER PRIMARY KEY, historical INTEGER NOT NULL, payload BLOB NOT NULL,
                items INTEGER NOT NULL, device_name TEXT NOT NULL DEFAULT '',
                has_statistics INTEGER NOT NULL DEFAULT 0, archive TEXT,
                flush_through INTEGER NOT NULL DEFAULT 0
            );
            CREATE TABLE IF NOT EXISTS pending (
                historical INTEGER NOT NULL, sequence_number INTEGER NOT NULL,
                batch_identifier TEXT NOT NULL UNIQUE, items INTEGER NOT NULL,
                workouts INTEGER NOT NULL, sleep INTEGER NOT NULL, ecgs INTEGER NOT NULL,
                failure TEXT, denied INTEGER DEFAULT 0, PRIMARY KEY(historical, sequence_number)
            );
            INSERT OR IGNORE INTO writer(id, writer_id) VALUES(1, lower(hex(randomblob(16))));
            """)
    }

    deinit { sqlite3_close(connection) }

    func bind(to archive: URL?) throws {
        let current = try cursor()
        guard current.archive != archive?.absoluteString else { return }
        if current.archive == nil, let archive {
            try execute("UPDATE writer SET archive = ?", text: archive.absoluteString)
            return
        }
        guard try next(historical: false) == nil,
              try next(historical: true) == nil,
              try !hasStagedRowsBoundToAnotherArchive(archive) else {
            throw MobileLogError.differentArchive
        }
        try execute("INSERT OR REPLACE INTO writer(id, writer_id) VALUES(1, lower(hex(randomblob(16))))")
        if let archive { try execute("UPDATE writer SET archive = ?", text: archive.absoluteString) }
    }

    private func hasStagedRowsBoundToAnotherArchive(_ target: URL?) throws -> Bool {
        let targetString = target?.absoluteString
        let sql: String
        if targetString == nil {
            sql = """
                SELECT EXISTS(SELECT 1 FROM location_observations WHERE archive IS NOT NULL)
                    OR EXISTS(SELECT 1 FROM staged_health_export_batches WHERE archive IS NOT NULL)
                """
            return try read(sql) { sqlite3_column_int($0, 0) != 0 }
        }
        sql = """
            SELECT EXISTS(SELECT 1 FROM location_observations WHERE archive IS NOT NULL AND archive != ?)
                OR EXISTS(SELECT 1 FROM staged_health_export_batches WHERE archive IS NOT NULL AND archive != ?)
            """
        return try (targetString ?? "").withCString { address in
            var statement: OpaquePointer?
            defer { sqlite3_finalize(statement) }
            guard sqlite3_prepare_v2(connection, sql, -1, &statement, nil) == SQLITE_OK,
                  sqlite3_bind_text(statement, 1, address, -1, nil) == SQLITE_OK,
                  sqlite3_bind_text(statement, 2, address, -1, nil) == SQLITE_OK,
                  sqlite3_step(statement) == SQLITE_ROW else { throw databaseError }
            return sqlite3_column_int(statement, 0) != 0
        }
    }

    func publish<Batch: MobileIngestBatch>(_ original: Batch, itemCount: Int, historical: Bool) throws {
        let cursor = try cursor()
        let number = (historical ? cursor.historical : cursor.live) + 1
        var batch = original
        batch.logPosition.writerID = cursor.writerID
        batch.logPosition.historical = historical
        batch.logPosition.sequenceNumber = number
        let health = batch as? Trawl_Health_HealthKitExportBatch
        let column = historical ? "historical" : "live"
        try execute("""
            INSERT INTO pending(historical, sequence_number, batch_identifier, items, workouts, sleep, ecgs)
            VALUES (\(historical), \(number), ?, \(itemCount), \(health?.workouts.count ?? 0),
                    \(health?.sleepSessions.count ?? 0), \(health?.electrocardiograms.count ?? 0))
            """, text: batch.clientBatchIdentifier)
        try execute("UPDATE writer SET \(column) = \(number)")
        // Publish the bytes before committing the position. A crash before
        // COMMIT leaves this same filename available for the next append.
        let file = fileURL(writerID: cursor.writerID, historical: historical, sequenceNumber: number)
        let payload = try batch.serializedData()
        #if os(iOS)
        try payload.write(to: file, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        #else
        try payload.write(to: file, options: .atomic)
        #endif
        let handle = try FileHandle(forWritingTo: file)
        defer { try? handle.close() }
        try handle.synchronize()
    }

    func saveLocationObservations(_ observations: Trawl_Location_LocationExportBatch, archive: URL?) throws {
        let payload = try observations.serializedData()
        let items = observations.points.count + observations.visits.count
        guard items > 0 else { return }
        var statement: OpaquePointer?
        defer { sqlite3_finalize(statement) }
        let insert = "INSERT INTO location_observations(payload,items,archive) VALUES (?,?,nullif(?,''))"
        try (archive?.absoluteString ?? "").withCString { address in
            try payload.withUnsafeBytes { bytes in
                guard sqlite3_prepare_v2(connection, insert, -1, &statement, nil) == SQLITE_OK,
                      sqlite3_bind_blob(statement, 1, bytes.baseAddress, Int32(bytes.count), nil) == SQLITE_OK,
                      sqlite3_bind_int64(statement, 2, Int64(items)) == SQLITE_OK,
                      sqlite3_bind_text(statement, 3, address, -1, nil) == SQLITE_OK,
                      sqlite3_step(statement) == SQLITE_DONE else { throw databaseError }
            }
        }
    }

    // Only the oldest, unacknowledged file may be in flight. Assign a position
    // when dispatching, so an offline backlog doesn't need a request per fix.
    func publishLocationObservations(archive: URL) throws -> PendingMobileUpload? {
        var batch = Trawl_Location_LocationExportBatch()
        var lastID: Int64 = 0
        let writer = try cursor().writerID
        do {
            var statement: OpaquePointer?
            defer { sqlite3_finalize(statement) }
            let select = """
                SELECT id, payload, archive FROM location_observations
                WHERE id <= (SELECT max(id) FROM location_observations WHERE flush_through=1)
                ORDER BY id
                """
            guard sqlite3_prepare_v2(connection, select, -1, &statement, nil) == SQLITE_OK else { throw databaseError }
            var size = 0
            while size < 256 * 1024 {
                let step = sqlite3_step(statement)
                if step == SQLITE_DONE { break }
                guard step == SQLITE_ROW, let bytes = sqlite3_column_blob(statement, 1) else { throw databaseError }
                if let target = sqlite3_column_text(statement, 2), String(cString: target) != archive.absoluteString {
                    if lastID == 0 { throw MobileLogError.differentArchive }
                    break
                }
                let count = Int(sqlite3_column_bytes(statement, 1))
                let observations = try Trawl_Location_LocationExportBatch(serializedBytes: Data(bytes: bytes, count: count))
                if lastID != 0 && batch.deviceName != observations.deviceName { break }
                batch.deviceName = observations.deviceName
                batch.points.append(contentsOf: observations.points)
                for var visit in observations.visits {
                    visit.visitIdentifier += "-\(writer)"
                    batch.visits.append(visit)
                }
                lastID = sqlite3_column_int64(statement, 0)
                size += count
            }
        }
        guard lastID > 0 else { return nil }
        batch.clientBatchIdentifier = "loc-" + UUID().uuidString.lowercased()
        batch.exportedAt = Google_Protobuf_Timestamp(date: Date())
        try publish(batch, itemCount: batch.points.count + batch.visits.count, historical: false)
        try execute("DELETE FROM location_observations WHERE id <= \(lastID)")
        return try next(historical: false)
    }

    private struct HealthBatchPackingTracker {
        private(set) var recordCount = 0
        private(set) var byteCount = 0
        private(set) var deviceName = ""
        private(set) var hasStatistics = false
        private(set) var archive: String?
        private(set) var hasRows = false

        mutating func canAppend(
            records: Int,
            bytes: Int,
            deviceName: String,
            hasStatistics: Bool,
            archive: String?
        ) -> Bool {
            guard hasRows else {
                self.recordCount = records
                self.byteCount = bytes
                self.deviceName = deviceName
                self.hasStatistics = hasStatistics
                self.archive = archive
                self.hasRows = true
                return true
            }
            if let existingArchive = self.archive, let incomingArchive = archive, existingArchive != incomingArchive {
                return false
            }
            if self.recordCount + records > MobileIngestLog.maximumHealthBatchRecordCount
                || self.byteCount + bytes > MobileIngestLog.maximumHealthBatchByteCount {
                return false
            }
            if self.deviceName != deviceName {
                return false
            }
            if self.hasStatistics && hasStatistics {
                return false
            }
            self.recordCount += records
            self.byteCount += bytes
            self.hasStatistics = self.hasStatistics || hasStatistics
            if self.archive == nil { self.archive = archive }
            return true
        }
    }

    func stageHealthExportBatch(
        _ batch: Trawl_Health_HealthKitExportBatch,
        historical: Bool,
        archive: URL?,
        readyForUpload: Bool
    ) throws -> Int {
        let items = MobileIngestLog.healthRecordCount(in: batch)
        let hasStatistics = batch.hasStatisticsWindow || !batch.dailyMetrics.isEmpty
        guard items > 0 || hasStatistics else { return 0 }
        var staged = batch
        staged.clearLogPosition()
        staged.clientBatchIdentifier = ""
        let payload = try staged.serializedData()
        var statement: OpaquePointer?
        defer { sqlite3_finalize(statement) }
        let insert = """
            INSERT INTO staged_health_export_batches(
                historical, payload, items, device_name, has_statistics, archive, flush_through
            ) VALUES (?, ?, ?, ?, ?, nullif(?, ''), ?)
            """
        try staged.deviceName.withCString { deviceName in
            try (archive?.absoluteString ?? "").withCString { address in
                try payload.withUnsafeBytes { bytes in
                    guard sqlite3_prepare_v2(connection, insert, -1, &statement, nil) == SQLITE_OK,
                          sqlite3_bind_int(statement, 1, historical ? 1 : 0) == SQLITE_OK,
                          sqlite3_bind_blob(statement, 2, bytes.baseAddress, Int32(bytes.count), nil) == SQLITE_OK,
                          sqlite3_bind_int64(statement, 3, Int64(items)) == SQLITE_OK,
                          sqlite3_bind_text(statement, 4, deviceName, -1, nil) == SQLITE_OK,
                          sqlite3_bind_int(statement, 5, hasStatistics ? 1 : 0) == SQLITE_OK,
                          sqlite3_bind_text(statement, 6, address, -1, nil) == SQLITE_OK,
                          sqlite3_bind_int(statement, 7, readyForUpload ? 1 : 0) == SQLITE_OK,
                          sqlite3_step(statement) == SQLITE_DONE else { throw databaseError }
                }
            }
        }
        return payload.count
    }

    func stagedHealthSummary(pairedArchive: String?) throws -> (batches: Int, items: Int, archive: String?) {
        var batches = 0
        var items = 0
        var firstArchive: String?
        var currentLane: Int?
        var tracker = HealthBatchPackingTracker()
        var statement: OpaquePointer?
        defer { sqlite3_finalize(statement) }
        let query = """
            SELECT historical, items, length(payload), device_name, has_statistics, archive
            FROM staged_health_export_batches
            ORDER BY historical, id
            """
        guard sqlite3_prepare_v2(connection, query, -1, &statement, nil) == SQLITE_OK else { throw databaseError }
        while true {
            let step = sqlite3_step(statement)
            if step == SQLITE_DONE { break }
            guard step == SQLITE_ROW else { throw databaseError }
            let lane = Int(sqlite3_column_int(statement, 0))
            let rowItems = Int(sqlite3_column_int64(statement, 1))
            let rowBytes = Int(sqlite3_column_int64(statement, 2))
            let rowDeviceName = sqlite3_column_text(statement, 3).map { String(cString: $0) } ?? ""
            let rowHasStatistics = sqlite3_column_int(statement, 4) != 0
            let rowArchive = sqlite3_column_text(statement, 5).map { String(cString: $0) }
            if firstArchive == nil, let rowArchive { firstArchive = rowArchive }
            items += rowItems

            let startsMismatchedArchiveRun = rowArchive != nil && pairedArchive != nil
                && rowArchive != pairedArchive && tracker.archive != rowArchive
            if currentLane != lane {
                currentLane = lane
                batches += 1
                tracker = HealthBatchPackingTracker()
                _ = tracker.canAppend(
                    records: rowItems, bytes: rowBytes, deviceName: rowDeviceName,
                    hasStatistics: rowHasStatistics, archive: rowArchive
                )
                continue
            }
            if startsMismatchedArchiveRun
                || !tracker.canAppend(
                    records: rowItems, bytes: rowBytes, deviceName: rowDeviceName,
                    hasStatistics: rowHasStatistics, archive: rowArchive
                ) {
                batches += 1
                tracker = HealthBatchPackingTracker()
                _ = tracker.canAppend(
                    records: rowItems, bytes: rowBytes, deviceName: rowDeviceName,
                    hasStatistics: rowHasStatistics, archive: rowArchive
                )
            }
        }
        return (batches, items, firstArchive)
    }

    // Pack ready HealthKit deltas into one upload up to the batch record and
    // byte caps so multi-type sweeps do not fragment into dozens of requests.
    func publishStagedHealthExportBatches(historical: Bool, archive: URL) throws -> PendingMobileUpload? {
        let lane = historical ? 1 : 0
        var packed = Trawl_Health_HealthKitExportBatch()
        var tracker = HealthBatchPackingTracker()
        var lastID: Int64 = 0
        do {
            var statement: OpaquePointer?
            defer { sqlite3_finalize(statement) }
            let select = """
                SELECT id, payload, items, device_name, has_statistics, archive
                FROM staged_health_export_batches
                WHERE historical = \(lane)
                  AND id <= (
                      SELECT max(id) FROM staged_health_export_batches
                      WHERE historical = \(lane) AND flush_through = 1
                  )
                ORDER BY id
                """
            guard sqlite3_prepare_v2(connection, select, -1, &statement, nil) == SQLITE_OK else { throw databaseError }
            while true {
                let step = sqlite3_step(statement)
                if step == SQLITE_DONE { break }
                guard step == SQLITE_ROW, let bytes = sqlite3_column_blob(statement, 1) else { throw databaseError }
                let rowArchive = sqlite3_column_text(statement, 5).map { String(cString: $0) }
                if let rowArchive, rowArchive != archive.absoluteString {
                    if !tracker.hasRows { throw MobileLogError.differentArchive }
                    break
                }
                let payloadLength = Int(sqlite3_column_bytes(statement, 1))
                let rowItems = Int(sqlite3_column_int64(statement, 2))
                let rowDeviceName = sqlite3_column_text(statement, 3).map { String(cString: $0) } ?? ""
                let rowHasStatistics = sqlite3_column_int(statement, 4) != 0
                guard tracker.canAppend(
                    records: rowItems, bytes: payloadLength, deviceName: rowDeviceName,
                    hasStatistics: rowHasStatistics, archive: rowArchive
                ) else { break }

                let candidate = try Trawl_Health_HealthKitExportBatch(
                    serializedBytes: Data(bytes: bytes, count: payloadLength)
                )
                if lastID == 0 { packed.deviceName = candidate.deviceName }
                packed.workouts.append(contentsOf: candidate.workouts)
                packed.sleepSessions.append(contentsOf: candidate.sleepSessions)
                packed.samples.append(contentsOf: candidate.samples)
                packed.correlations.append(contentsOf: candidate.correlations)
                packed.activitySummaries.append(contentsOf: candidate.activitySummaries)
                packed.electrocardiograms.append(contentsOf: candidate.electrocardiograms)
                packed.audiograms.append(contentsOf: candidate.audiograms)
                packed.clinicalRecords.append(contentsOf: candidate.clinicalRecords)
                packed.deletedHealthkitSampleUuids.append(contentsOf: candidate.deletedHealthkitSampleUuids)
                if rowHasStatistics {
                    if candidate.hasStatisticsWindow { packed.statisticsWindow = candidate.statisticsWindow }
                    packed.dailyMetrics.append(contentsOf: candidate.dailyMetrics)
                }
                lastID = sqlite3_column_int64(statement, 0)
            }
        }
        guard lastID > 0 else { return nil }
        packed.clientBatchIdentifier = "ios-" + UUID().uuidString.lowercased()
        packed.exportedAt = Google_Protobuf_Timestamp(date: Date())
        try publish(packed, itemCount: MobileIngestLog.healthRecordCount(in: packed), historical: historical)
        try execute("DELETE FROM staged_health_export_batches WHERE historical = \(lane) AND id <= \(lastID)")
        return try next(historical: historical)
    }

    func fileURL(writerID: String, historical: Bool, sequenceNumber: UInt64) -> URL {
        directory.appending(path: "\(writerID)-\(historical ? "history" : "live")-\(sequenceNumber).pb")
    }

    func next(historical: Bool) throws -> PendingMobileUpload? {
        try read("""
            SELECT sequence_number, batch_identifier, writer_id FROM pending, writer
            WHERE pending.historical = \(historical) ORDER BY sequence_number LIMIT 1
            """, empty: .some(nil)) { row in
            PendingMobileUpload(
                fileURL: fileURL(
                    writerID: String(cString: sqlite3_column_text(row, 2)), historical: historical,
                    sequenceNumber: UInt64(sqlite3_column_int64(row, 0))
                ),
                writerID: String(cString: sqlite3_column_text(row, 2)),
                sequenceNumber: UInt64(sqlite3_column_int64(row, 0)),
                batchIdentifier: String(cString: sqlite3_column_text(row, 1))
            )
        }
    }

    func cursor() throws -> MobileLogCursor {
        try read("SELECT writer_id, live, historical, archive FROM writer") { row in
            MobileLogCursor(
                archive: sqlite3_column_text(row, 3).map { String(cString: $0) },
                writerID: String(cString: sqlite3_column_text(row, 0)),
                live: UInt64(sqlite3_column_int64(row, 1)),
                historical: UInt64(sqlite3_column_int64(row, 2))
            )
        }
    }

    func transaction<T>(_ body: () throws -> T) throws -> T {
        try execute("BEGIN IMMEDIATE")
        do {
            let result = try body()
            try execute("COMMIT")
            return result
        } catch {
            try? execute("ROLLBACK")
            throw error
        }
    }

    private var databaseError: NSError {
        NSError(domain: "org.opentrawl.outbox", code: Int(sqlite3_errcode(connection)), userInfo: [
            NSLocalizedDescriptionKey: "Outbox: \(String(cString: sqlite3_errmsg(connection)))",
        ])
    }

    func execute(_ sql: String, text: String? = nil) throws {
        guard let text else {
            guard sqlite3_exec(connection, sql, nil, nil, nil) == SQLITE_OK else { throw databaseError }
            return
        }
        try text.withCString { bytes in
            var statement: OpaquePointer?
            defer { sqlite3_finalize(statement) }
            guard sqlite3_prepare_v2(connection, sql, -1, &statement, nil) == SQLITE_OK,
                  sqlite3_bind_text(statement, 1, bytes, -1, nil) == SQLITE_OK,
                  sqlite3_step(statement) == SQLITE_DONE else { throw databaseError }
        }
    }

    func executeUpdatingRowCount(_ sql: String) throws -> Int {
        try execute(sql)
        return Int(sqlite3_changes(connection))
    }

    func read<T>(_ sql: String, empty: T? = nil, decode: (OpaquePointer) -> T) throws -> T {
        var statement: OpaquePointer?
        defer { sqlite3_finalize(statement) }
        guard sqlite3_prepare_v2(connection, sql, -1, &statement, nil) == SQLITE_OK,
              let statement else { throw databaseError }
        let status = sqlite3_step(statement)
        if status == SQLITE_DONE, let empty { return empty }
        guard status == SQLITE_ROW else { throw databaseError }
        return decode(statement)
    }
}
