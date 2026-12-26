import Foundation
import Security
import TrawlClient

/// Network boundary between the mobile backend and one OpenTrawl home
/// (today a Mac archive over Tailscale/HTTPS; later an encrypted vault relay
/// or sealed cloud home implementing the same contract).
public protocol RemoteArchiveHomeTransport: TrawlClient, Sendable {
    var endpointConfiguration: RemoteArchiveEndpointConfiguration { get }
    func mobileLogProgress(
        source: MobileIngestSource, writerID: String, historical: Bool
    ) async throws -> Trawl_App_MobileLogProgress
}

extension HTTPTrawlClient: RemoteArchiveHomeTransport {
    public var endpointConfiguration: RemoteArchiveEndpointConfiguration {
        configuration
    }
}

/// Persists device credentials (such as the home archive access token) without
/// coupling the mobile backend to a concrete Apple Keychain process.
public protocol SecretCredentialStore: Sendable {
    func readSecret(account: String) -> Data?
    @discardableResult
    func writeSecret(_ data: Data, account: String) -> OSStatus
    func deleteSecret(account: String)
}

/// Every operation names an access group. An unqualified Keychain read or
/// update can match an item in *any* group the process is entitled to use.
public struct KeychainSecretCredentialStore: SecretCredentialStore {
    private static let appPrefix = Bundle.main.object(forInfoDictionaryKey: "OpenTrawlKeychainPrefix") as? String
    private let accessGroup: String?
    private let service: String

    public init() {
        self.init(group: Self.appPrefix.map { $0 + "org.opentrawl.ios" }, service: "org.opentrawl.ios")
    }

    private init(group: String?, service: String) {
        self.accessGroup = group
        self.service = service
    }

    static let inbox = KeychainSecretCredentialStore(
        group: OpenTrawlSharedContainer.appGroupIdentifier, service: "org.opentrawl.ios.share"
    )

    private func query(account: String) -> [String: Any]? {
        guard let accessGroup else { return nil }
        return [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrAccessGroup as String: accessGroup,
            kSecAttrService as String: service,
            kSecAttrAccount as String: account,
            kSecAttrSynchronizable as String: false,
        ]
    }

    public func readSecret(account: String) -> Data? {
        guard var query = query(account: account) else { return nil }
        query[kSecReturnData as String] = true
        query[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess else { return nil }
        return result as? Data
    }

    @discardableResult
    public func writeSecret(_ data: Data, account: String) -> OSStatus {
        guard var query = query(account: account) else { return errSecMissingEntitlement }
        let attributes: [String: Any] = [
            kSecValueData as String: data,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        ]
        let status = SecItemUpdate(query as CFDictionary, attributes as CFDictionary)
        guard status == errSecItemNotFound else { return status }
        query.merge(attributes) { _, updated in updated }
        return SecItemAdd(query as CFDictionary, nil)
    }

    public func deleteSecret(account: String) {
        guard let query = query(account: account) else { return }
        SecItemDelete(query as CFDictionary)
    }

    // Earlier builds mirrored local credentials into the Mac pairing group.
    // Preserve a mirror-only pairing before removing the local copies. The
    // synchronisable iCloud pairing uses a different service and is untouched.
    func retireLocalMirror(account: String) {
        guard let prefix = Self.appPrefix else { return }
        let mirror = Self(group: prefix + ICloudPairingStore.defaultSharedAccessGroupSuffix, service: service)
        if let token = mirror.readSecret(account: account) {
            if readSecret(account: account) == nil {
                guard writeSecret(token, account: account) == errSecSuccess else { return }
            }
            mirror.deleteSecret(account: account)
        }
        mirror.deleteSecret(account: "archive-server-address")
        deleteSecret(account: "archive-server-address")
    }
}

/// In-memory credential store for headless tests and Stebe scenarios.
public final class InMemorySecretCredentialStore: SecretCredentialStore, @unchecked Sendable {
    private let lock = NSLock()
    private var secrets: [String: Data] = [:]

    public init(initialSecrets: [String: Data] = [:]) {
        self.secrets = initialSecrets
    }

    public func readSecret(account: String) -> Data? {
        lock.lock()
        defer { lock.unlock() }
        return secrets[account]
    }

    @discardableResult
    public func writeSecret(_ data: Data, account: String) -> OSStatus {
        lock.lock()
        defer { lock.unlock() }
        secrets[account] = data
        return errSecSuccess
    }

    public func deleteSecret(account: String) {
        lock.lock()
        defer { lock.unlock() }
        secrets.removeValue(forKey: account)
    }
}
