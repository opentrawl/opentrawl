import Foundation
import OSLog

/// Bounded, append-only diagnostic log stored in the app's Application Support
/// directory so real device sync failures can be diagnosed cleanly without
/// relying solely on transient unified logging. Never log private sample values
/// or bearer tokens here.
public actor MobileSyncDiagnosticLog {
    private let fileURL: URL
    private let maximumBytes: Int
    private let formatter: ISO8601DateFormatter

    public init(baseDirectoryURL: URL, maximumBytes: Int = 256 * 1024) {
        self.fileURL = baseDirectoryURL.appendingPathComponent("sync.log", isDirectory: false)
        self.maximumBytes = maximumBytes
        let fmt = ISO8601DateFormatter()
        fmt.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        self.formatter = fmt
        try? FileManager.default.createDirectory(at: baseDirectoryURL, withIntermediateDirectories: true)
    }

    public func record(category: String, message: String) {
        let timestamp = formatter.string(from: Date())
        let line = "[\(timestamp)] [\(category)] \(message)\n"
        guard let data = line.data(using: .utf8) else { return }

        if FileManager.default.fileExists(atPath: fileURL.path) {
            if let attrs = try? FileManager.default.attributesOfItem(atPath: fileURL.path),
               let size = attrs[.size] as? Int,
               size > maximumBytes {
                if let existing = try? Data(contentsOf: fileURL), existing.count > maximumBytes / 2 {
                    let tail = existing.suffix(maximumBytes / 2)
                    try? tail.write(to: fileURL, options: .atomic)
                }
            }
            if let handle = try? FileHandle(forWritingTo: fileURL) {
                _ = try? handle.seekToEnd()
                try? handle.write(contentsOf: data)
                try? handle.close()
                return
            }
        }
        #if os(iOS)
        try? data.write(to: fileURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        #else
        try? data.write(to: fileURL, options: [.atomic])
        #endif
    }
}
