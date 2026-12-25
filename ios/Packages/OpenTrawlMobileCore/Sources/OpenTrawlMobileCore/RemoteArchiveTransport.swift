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
    func ingestRemindersBatch(
        _ batch: Trawl_Reminders_RemindersExportBatch
    ) async throws -> Trawl_Reminders_RemindersBatchIngestResponse
    func ingestInboxBatch(
        _ batch: Trawl_Inbox_InboxDropBatch,
        timeout: TimeInterval
    ) async throws -> Trawl_Inbox_InboxDropIngestResponse
    func ingestLocationBatch(
        _ batch: Trawl_Location_LocationExportBatch
    ) async throws -> Trawl_Location_LocationBatchIngestResponse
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

/// Keychain store using `AfterFirstUnlockThisDeviceOnly` so background syncs
/// and the iOS Share Extension can authenticate to the user's home archive
/// even while the iPhone screen is locked.
///
/// When `sharedAccessGroupSuffix` is configured, reads check the shared access
/// group first and fall back to the default app keychain (preserving existing
/// pairings seamlessly), and writes mirror into the shared group when entitled.
public struct KeychainSecretCredentialStore: SecretCredentialStore {
    private let serviceIdentifier: String
    private let sharedAccessGroupSuffix: String?

    public init(
        serviceIdentifier: String = "org.opentrawl.ios",
        sharedAccessGroupSuffix: String? = "org.opentrawl.shared"
    ) {
        self.serviceIdentifier = serviceIdentifier
        self.sharedAccessGroupSuffix = sharedAccessGroupSuffix
    }

    public func readSecret(account: String) -> Data? {
        if let accessGroup = resolvedSharedAccessGroup(),
           let shared = readSingleSecret(account: account, accessGroup: accessGroup) {
            return shared
        }
        return readSingleSecret(account: account, accessGroup: nil)
    }

    @discardableResult
    public func writeSecret(_ data: Data, account: String) -> OSStatus {
        let primaryStatus = writeSingleSecret(data, account: account, accessGroup: nil)
        if let accessGroup = resolvedSharedAccessGroup() {
            let sharedStatus = writeSingleSecret(data, account: account, accessGroup: accessGroup)
            if primaryStatus == errSecSuccess || sharedStatus == errSecSuccess {
                return errSecSuccess
            }
            return sharedStatus
        }
        return primaryStatus
    }

    public func deleteSecret(account: String) {
        deleteSingleSecret(account: account, accessGroup: nil)
        if let accessGroup = resolvedSharedAccessGroup() {
            deleteSingleSecret(account: account, accessGroup: accessGroup)
        }
    }

    /// Mirrors an existing default-keychain secret into the shared keychain
    /// access group so app extensions (such as the Share Sheet) can read it.
    public func mirrorSecretToSharedGroupIfPresent(account: String) {
        guard let accessGroup = resolvedSharedAccessGroup() else { return }
        if readSingleSecret(account: account, accessGroup: accessGroup) != nil {
            return
        }
        if let existing = readSingleSecret(account: account, accessGroup: nil) {
            _ = writeSingleSecret(existing, account: account, accessGroup: accessGroup)
        }
    }

    private func readSingleSecret(account: String, accessGroup: String?) -> Data? {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceIdentifier,
            kSecAttrAccount as String: account,
            kSecReturnData as String: true,
            kSecMatchLimit as String: kSecMatchLimitOne,
        ]
        if let accessGroup {
            query[kSecAttrAccessGroup as String] = accessGroup
        }
        var result: AnyObject?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        guard status == errSecSuccess else { return nil }
        return result as? Data
    }

    private func writeSingleSecret(_ data: Data, account: String, accessGroup: String?) -> OSStatus {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceIdentifier,
            kSecAttrAccount as String: account,
        ]
        if let accessGroup {
            query[kSecAttrAccessGroup as String] = accessGroup
        }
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

    private func deleteSingleSecret(account: String, accessGroup: String?) {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceIdentifier,
            kSecAttrAccount as String: account,
        ]
        if let accessGroup {
            query[kSecAttrAccessGroup as String] = accessGroup
        }
        SecItemDelete(query as CFDictionary)
    }

    /// Resolves the app's team prefix at runtime from a probe keychain entry
    /// without hardcoding any Apple Team ID in source code.
    private func resolvedSharedAccessGroup() -> String? {
        guard let suffix = sharedAccessGroupSuffix, !suffix.isEmpty else { return nil }
        let probeAccount = "opentrawl-access-group-probe"
        let probeQuery: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: serviceIdentifier,
            kSecAttrAccount as String: probeAccount,
            kSecReturnAttributes as String: true,
        ]
        var result: AnyObject?
        var status = SecItemCopyMatching(probeQuery as CFDictionary, &result)
        if status == errSecItemNotFound {
            var addQuery = probeQuery
            addQuery[kSecValueData as String] = Data("1".utf8)
            addQuery[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
            status = SecItemAdd(addQuery as CFDictionary, &result)
        }
        guard status == errSecSuccess,
              let dict = result as? [String: Any],
              let fullGroup = dict[kSecAttrAccessGroup as String] as? String,
              let dotIndex = fullGroup.firstIndex(of: ".") else {
            return nil
        }
        let prefix = fullGroup[..<dotIndex]
        guard !prefix.isEmpty else { return nil }
        return "\(prefix).\(suffix)"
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
