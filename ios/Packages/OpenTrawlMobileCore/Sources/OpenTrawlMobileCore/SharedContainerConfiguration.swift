import Foundation
import TrawlClient

/// Shared storage coordinates between the main OpenTrawl iOS app, the
/// `OpenTrawlShare` Share Extension, and `AppIntents` drop actions.
///
/// Uses App Group `group.org.opentrawl.ios` when available (entitled iOS
/// builds) and falls back cleanly to the app's Application Support directory
/// on macOS or unentitled preview environments.
public enum OpenTrawlSharedContainer {
    public static let appGroupIdentifier = "group.org.opentrawl.ios"
    public static let savedServerAddressKey = "OpenTrawlHomeArchiveServerAddress"
    public static let savedServerAddressKeychainAccount = "archive-server-address"
    public static let accessTokenAccount = "archive-access-token"

    public static func sharedDefaults() -> UserDefaults {
        UserDefaults(suiteName: appGroupIdentifier) ?? .standard
    }

    public static func outboxRootDirectory(streamName: String) -> URL {
        if let containerURL = FileManager.default.containerURL(
            forSecurityApplicationGroupIdentifier: appGroupIdentifier
        ) {
            return containerURL
                .appendingPathComponent("opentrawl-mobile-outbox", isDirectory: true)
                .appendingPathComponent(streamName, isDirectory: true)
        }
        let appSupport = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
        return appSupport
            .appendingPathComponent("opentrawl-mobile-outbox", isDirectory: true)
            .appendingPathComponent(streamName, isDirectory: true)
    }

    public static func tokenAccount(for url: URL) -> String {
        "archive-token:" + RemoteArchiveEndpointConfiguration.originKey(for: url)
    }

    /// Resolves the paired home archive endpoint from shared App Group defaults,
    /// the shared Keychain access group, or iCloud Keychain auto-pairing so the
    /// Share Extension and App Intents work automatically over Tailscale even
    /// before the user opens the main app.
    public static func loadPairedEndpointConfiguration(
        credentialStore: any SecretCredentialStore = KeychainSecretCredentialStore(),
        fallbackDefaults: UserDefaults = .standard
    ) -> RemoteArchiveEndpointConfiguration? {
        if let cloudRecord = ICloudPairingStore().read(),
           let cloudURL = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: cloudRecord.serverBaseURLString),
           RemoteArchiveEndpointConfiguration.usesEncryptedOrLoopbackTransport(for: cloudURL),
           !cloudRecord.bearerToken.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            return RemoteArchiveEndpointConfiguration(serverBaseURL: cloudURL, bearerToken: cloudRecord.bearerToken)
        }
        let groupDefaults = sharedDefaults()
        let keychainAddress = credentialStore
            .readSecret(account: savedServerAddressKeychainAccount)
            .flatMap { String(data: $0, encoding: .utf8) }
        let rawAddress = (groupDefaults.string(forKey: savedServerAddressKey)
            ?? keychainAddress
            ?? fallbackDefaults.string(forKey: savedServerAddressKey)
            ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if !rawAddress.isEmpty,
           let url = RemoteArchiveEndpointConfiguration.normalizedServerBaseURL(from: rawAddress),
           RemoteArchiveEndpointConfiguration.usesEncryptedOrLoopbackTransport(for: url),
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
