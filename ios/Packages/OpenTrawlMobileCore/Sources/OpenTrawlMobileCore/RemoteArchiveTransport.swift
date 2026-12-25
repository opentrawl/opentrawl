import Foundation
import Security
import TrawlClient

/// Network boundary between the mobile backend and one OpenTrawl home
/// (today a Mac archive over Tailscale/HTTPS; later an encrypted vault relay
/// or sealed cloud home implementing the same contract).
public protocol RemoteArchiveHomeTransport: TrawlClient, Sendable {
    var endpointConfiguration: RemoteArchiveEndpointConfiguration { get }
    func ingestHealthBatch(
        _ batch: Trawl_Health_HealthKitExportBatch
    ) async throws -> Trawl_Health_HealthKitExportBatchIngestResponse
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

/// Keychain store using `AfterFirstUnlockThisDeviceOnly` so background HealthKit
/// syncs can authenticate to the user's home archive even while the iPhone screen
/// is locked.
public struct KeychainSecretCredentialStore: SecretCredentialStore {
    private let serviceIdentifier: String

    public init(serviceIdentifier: String = "org.opentrawl.ios") {
        self.serviceIdentifier = serviceIdentifier
    }

    public func readSecret(account: String) -> Data? {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceIdentifier,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        var result: AnyObject?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        guard status == errSecSuccess else { return nil }
        return result as? Data
    }

    @discardableResult
    public func writeSecret(_ data: Data, account: String) -> OSStatus {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceIdentifier,
            kSecAttrAccount as String: account,
        ]
        let attributes: [String: Any] = [
            kSecValueData as String: data,
            kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly,
        ]
        let updateStatus = SecItemUpdate(query as CFDictionary, attributes as CFDictionary)
        if updateStatus != errSecItemNotFound {
            return updateStatus
        }
        var insertItem = query
        insertItem.merge(attributes) { _, updated in updated }
        return SecItemAdd(insertItem as CFDictionary, nil)
    }

    public func deleteSecret(account: String) {
        let query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceIdentifier,
            kSecAttrAccount as String: account,
        ]
        SecItemDelete(query as CFDictionary)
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
