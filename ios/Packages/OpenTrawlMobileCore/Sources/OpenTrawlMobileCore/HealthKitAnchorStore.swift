import Foundation

/// The filtered query must keep its original start date for the lifetime of
/// its anchor. Array order is the order in which to resume history.
struct HealthKitCollectionSchedule: Codable, Sendable {
    struct RecentQuery: Codable, Sendable {
        let typeIdentifier: String
        let startDate: Date
        var anchorData: Data?
    }

    var recentQueries: [RecentQuery] = []
    var nextLiveTypeIdentifier: String?
}

/// Persists per-HealthKit-type `HKQueryAnchor` blobs and snapshot content
/// digests atomically on disk with background-accessible file protection.
public actor HealthKitAnchorStore {
    private let anchorsDirectoryURL: URL

    public init(baseDirectoryURL: URL) throws {
        self.anchorsDirectoryURL = baseDirectoryURL.appendingPathComponent("health-anchors", isDirectory: true)
        try FileManager.default.createDirectory(at: anchorsDirectoryURL, withIntermediateDirectories: true)
        Self.applyBackgroundSafeAttributes(to: anchorsDirectoryURL)
    }

    public func readAnchorData(forTypeIdentifier identifier: String) throws -> Data? {
        try readIfPresent(anchorFileURL(for: identifier))
    }

    public func saveAnchorData(_ data: Data, forTypeIdentifier identifier: String) throws {
        try writeAtomically(data, to: anchorFileURL(for: identifier))
    }

    private var scheduleURL: URL {
        anchorsDirectoryURL.appendingPathComponent("collection.plist")
    }

    func readSchedule() throws -> HealthKitCollectionSchedule {
        guard let data = try readIfPresent(scheduleURL) else { return HealthKitCollectionSchedule() }
        return try PropertyListDecoder().decode(HealthKitCollectionSchedule.self, from: data)
    }

    func saveSchedule(_ schedule: HealthKitCollectionSchedule) throws {
        try writeAtomically(PropertyListEncoder().encode(schedule), to: scheduleURL)
    }

    private func readIfPresent(_ url: URL) throws -> Data? {
        do {
            return try Data(contentsOf: url)
        } catch CocoaError.fileReadNoSuchFile {
            return nil
        }
    }

    public func readSnapshotDigest(named key: String) -> String? {
        guard let data = try? Data(contentsOf: digestFileURL(named: key)) else { return nil }
        return String(data: data, encoding: .utf8)
    }

    public func snapshotDigestModificationDate(named key: String) -> Date? {
        let attributes = try? FileManager.default.attributesOfItem(atPath: digestFileURL(named: key).path)
        return attributes?[.modificationDate] as? Date
    }

    public func saveSnapshotDigest(_ digest: String, named key: String) throws {
        try writeAtomically(Data(digest.utf8), to: digestFileURL(named: key))
    }

    public func resetAllAnchors() throws {
        let contents = (try? FileManager.default.contentsOfDirectory(
            at: anchorsDirectoryURL,
            includingPropertiesForKeys: nil
        )) ?? []
        for fileURL in contents {
            try? FileManager.default.removeItem(at: fileURL)
        }
    }

    private func writeAtomically(_ data: Data, to targetURL: URL) throws {
        #if os(iOS)
        try data.write(to: targetURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        #else
        try data.write(to: targetURL, options: [.atomic])
        #endif
        Self.applyBackgroundSafeAttributes(to: targetURL)
    }

    private func anchorFileURL(for identifier: String) -> URL {
        let safeName = identifier.replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: ":", with: "_")
        return anchorsDirectoryURL.appendingPathComponent("\(safeName).anchor", isDirectory: false)
    }

    private func digestFileURL(named key: String) -> URL {
        let safeName = key.replacingOccurrences(of: "/", with: "_")
        return anchorsDirectoryURL.appendingPathComponent("\(safeName).sha256", isDirectory: false)
    }

    private static func applyBackgroundSafeAttributes(to url: URL) {
        var mutableURL = url
        var resourceValues = URLResourceValues()
        resourceValues.isExcludedFromBackup = true
        try? mutableURL.setResourceValues(resourceValues)
        #if os(iOS)
        try? FileManager.default.setAttributes(
            [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication],
            ofItemAtPath: url.path
        )
        #endif
    }
}
