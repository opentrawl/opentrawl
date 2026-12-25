import CryptoKit
import Foundation
import TrawlClient

/// Bounded on-disk cache for full-resolution photos fetched from the archive
/// Mac's `/app/photo` endpoint, keyed by server origin and trawl link.
public actor RemotePhotoDiskCache {
    public enum PhotoLoadResult: Sendable, Equatable {
        case loaded(Data)
        case unavailable(String)
    }

    private let cacheDirectoryURL: URL
    private let maximumDiskBytes: Int

    public init(cacheDirectoryURL: URL, maximumDiskBytes: Int = 200 * 1024 * 1024) {
        self.cacheDirectoryURL = cacheDirectoryURL
        self.maximumDiskBytes = maximumDiskBytes
        try? FileManager.default.createDirectory(at: cacheDirectoryURL, withIntermediateDirectories: true)
        Self.applyCacheAttributes(to: cacheDirectoryURL)
    }

    public func photoData(
        for link: GloballyRoutableTrawlLink,
        using transport: any RemoteArchiveHomeTransport
    ) async -> PhotoLoadResult {
        let originKey = RemoteArchiveEndpointConfiguration.originKey(for: transport.endpointConfiguration.serverBaseURL)
        let fileURL = cachedFileURL(originKey: originKey, link: link)
        if let cached = try? Data(contentsOf: fileURL), !cached.isEmpty {
            try? FileManager.default.setAttributes([.modificationDate: Date()], ofItemAtPath: fileURL.path)
            return .loaded(cached)
        }

        do {
            guard let data = try await transport.photoImageData(for: link), !data.isEmpty else {
                return .unavailable("The archive Mac returned no image data for this photo.")
            }
            #if os(iOS)
            try? data.write(to: fileURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
            #else
            try? data.write(to: fileURL, options: [.atomic])
            #endif
            Self.applyCacheAttributes(to: fileURL)
            pruneIfNeeded()
            return .loaded(data)
        } catch let error as TrawlClientError {
            return .unavailable(error.localizedDescription)
        } catch {
            return .unavailable(error.localizedDescription)
        }
    }

    public func clearAll() {
        let contents = (try? FileManager.default.contentsOfDirectory(at: cacheDirectoryURL, includingPropertiesForKeys: nil)) ?? []
        for fileURL in contents {
            try? FileManager.default.removeItem(at: fileURL)
        }
    }

    private func cachedFileURL(originKey: String, link: GloballyRoutableTrawlLink) -> URL {
        let digest = SHA256.hash(data: Data("\(originKey)|\(link.globallyRoutableTrawlLink)".utf8))
        let hex = digest.map { String(format: "%02x", $0) }.joined()
        return cacheDirectoryURL.appendingPathComponent("\(hex).img", isDirectory: false)
    }

    private func pruneIfNeeded() {
        let keys: [URLResourceKey] = [.fileSizeKey, .contentModificationDateKey]
        guard let urls = try? FileManager.default.contentsOfDirectory(
            at: cacheDirectoryURL,
            includingPropertiesForKeys: keys,
            options: [.skipsHiddenFiles]
        ) else { return }

        var entries: [(url: URL, size: Int, modified: Date)] = []
        var totalBytes = 0
        for url in urls {
            let values = try? url.resourceValues(forKeys: Set(keys))
            let size = values?.fileSize ?? 0
            let modified = values?.contentModificationDate ?? .distantPast
            totalBytes += size
            entries.append((url, size, modified))
        }
        guard totalBytes > maximumDiskBytes else { return }
        for entry in entries.sorted(by: { $0.modified < $1.modified }) {
            guard totalBytes > maximumDiskBytes else { break }
            try? FileManager.default.removeItem(at: entry.url)
            totalBytes -= entry.size
        }
    }

    private static func applyCacheAttributes(to url: URL) {
        var mutableURL = url
        var resourceValues = URLResourceValues()
        resourceValues.isExcludedFromBackup = true
        try? mutableURL.setResourceValues(resourceValues)
    }
}
