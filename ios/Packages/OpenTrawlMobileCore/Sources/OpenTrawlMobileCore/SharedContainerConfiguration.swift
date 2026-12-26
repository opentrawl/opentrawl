import Foundation
import Security
import TrawlClient

public enum OpenTrawlSharedContainer {
    public static let appGroupIdentifier = "group.org.opentrawl.ios"
    public static let savedServerAddressKey = "OpenTrawlHomeArchiveServerAddress"
    static let inShareExtension = Bundle.main.bundleURL.pathExtension == "appex"

    static func outboxRootDirectory(for source: MobileIngestSource) throws -> URL {
        let container: URL
        #if os(iOS)
        if source == .inbox {
            guard let shared = FileManager.default.containerURL(
                forSecurityApplicationGroupIdentifier: appGroupIdentifier
            ) else {
                // A file saved inside the extension sandbox is lost on dismissal.
                throw CocoaError(.fileWriteNoPermission)
            }
            container = shared
        } else {
            container = URL.applicationSupportDirectory
        }
        #else
        container = URL.applicationSupportDirectory
        #endif
        return container
            .appending(path: "opentrawl-mobile-outbox", directoryHint: .isDirectory)
            .appending(path: source.rawValue, directoryHint: .isDirectory)
    }

    public static func tokenAccount(for url: URL) -> String {
        "archive-token:" + RemoteArchiveEndpointConfiguration.originKey(for: url)
    }

    static func pairedArchiveURL() -> URL? {
        guard !inShareExtension,
              let address = UserDefaults.standard.string(forKey: savedServerAddressKey),
              let url = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: address),
              RemoteArchiveEndpointConfiguration.usesEncryptedOrLoopbackTransport(for: url),
              url.user == nil, url.password == nil else { return nil }
        return url
    }

    static func appEndpoint(
        credentialStore: any SecretCredentialStore = KeychainSecretCredentialStore()
    ) -> RemoteArchiveEndpointConfiguration? {
        guard let url = pairedArchiveURL(),
              let data = credentialStore.readSecret(account: tokenAccount(for: url)),
              let token = String(data: data, encoding: .utf8), !token.isEmpty else { return nil }
        return RemoteArchiveEndpointConfiguration(serverBaseURL: url, bearerToken: token)
    }
}

/// One device-only Keychain item keeps the URL, writer and upload credential
/// together when the app changes pairing while the extension is running.
struct InboxUploadCredential: Codable, Equatable {
    let archive: URL
    let writerID: String
    let token: String

    private static let account = "inbox-upload"
    private static let keychain = KeychainSecretCredentialStore.inbox

    static func load() -> Self? {
        guard let data = keychain.readSecret(account: account) else { return nil }
        return try? PropertyListDecoder().decode(Self.self, from: data)
    }

    func save() throws {
        let data = try PropertyListEncoder().encode(self)
        guard Self.keychain.writeSecret(data, account: Self.account) == errSecSuccess,
              Self.load() == self else { throw CocoaError(.fileWriteNoPermission) }
    }

    static func clear() {
        keychain.deleteSecret(account: account)
    }
}
