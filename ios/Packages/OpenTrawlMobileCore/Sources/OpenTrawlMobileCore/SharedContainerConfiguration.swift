import Foundation
import TrawlClient

public enum OpenTrawlSharedContainer {
    public static let appGroupIdentifier = "group.org.opentrawl.ios"
    public static let savedServerAddressKey = "OpenTrawlHomeArchiveServerAddress"
    public static let savedServerAddressKeychainAccount = "archive-server-address"
    public static let accessTokenAccount = "archive-access-token"

    public static func sharedDefaults() -> UserDefaults {
        UserDefaults(suiteName: appGroupIdentifier) ?? .standard
    }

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

    // Only the app adopts an iCloud pairing. The extension must use the
    // destination selected by the app, even during a change of credentials.
    static func pairedArchiveURL(
        credentialStore: any SecretCredentialStore = KeychainSecretCredentialStore(),
        fallbackDefaults: UserDefaults = .standard
    ) -> URL? {
        let address = sharedDefaults().string(forKey: savedServerAddressKey)
            ?? credentialStore.readSecret(account: savedServerAddressKeychainAccount)
                .flatMap { String(data: $0, encoding: .utf8) }
            ?? fallbackDefaults.string(forKey: savedServerAddressKey)
        guard let address,
              let url = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: address),
              RemoteArchiveEndpointConfiguration.usesEncryptedOrLoopbackTransport(for: url),
              url.user == nil, url.password == nil else { return nil }
        return url
    }

    public static func loadPairedEndpointConfiguration(
        credentialStore: any SecretCredentialStore = KeychainSecretCredentialStore(),
        fallbackDefaults: UserDefaults = .standard
    ) -> RemoteArchiveEndpointConfiguration? {
        if let url = pairedArchiveURL(credentialStore: credentialStore, fallbackDefaults: fallbackDefaults),
           let tokenData = credentialStore.readSecret(account: tokenAccount(for: url)),
           let token = String(data: tokenData, encoding: .utf8),
           !token.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return RemoteArchiveEndpointConfiguration(serverBaseURL: url, bearerToken: token)
        }
        return nil
    }

    public static func mirrorServerAddressToSharedDefaults(
        _ address: String,
        credentialStore: any SecretCredentialStore = KeychainSecretCredentialStore()
    ) {
        let trimmed = address.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty {
            UserDefaults(suiteName: appGroupIdentifier)?.removeObject(forKey: savedServerAddressKey)
            credentialStore.deleteSecret(account: savedServerAddressKeychainAccount)
        } else {
            UserDefaults(suiteName: appGroupIdentifier)?.set(trimmed, forKey: savedServerAddressKey)
            _ = credentialStore.writeSecret(Data(trimmed.utf8), account: savedServerAddressKeychainAccount)
        }
    }
}
