import Foundation
import Security

/// One home archive pairing record synchronised across the user's own Macs and
/// iPhones through Apple's end-to-end encrypted iCloud Keychain, using the
/// shared `<TeamID>.org.opentrawl.shared` keychain access group.
public struct HomeArchiveCloudPairingRecord: Codable, Sendable, Equatable {
  public let serverBaseURLString: String
  public let bearerToken: String
  public let tokenIdentifier: String
  public let hostDisplayName: String
  public let updatedAtUnixSeconds: Int64

  public init(
    serverBaseURLString: String,
    bearerToken: String,
    tokenIdentifier: String,
    hostDisplayName: String,
    updatedAtUnixSeconds: Int64 = Int64(Date().timeIntervalSince1970)
  ) {
    self.serverBaseURLString = serverBaseURLString
    self.bearerToken = bearerToken
    self.tokenIdentifier = tokenIdentifier
    self.hostDisplayName = hostDisplayName
    self.updatedAtUnixSeconds = updatedAtUnixSeconds
  }
}

public enum ICloudPairingReadResult: Sendable, Equatable {
  case found(HomeArchiveCloudPairingRecord)
  case notFound
  case unavailable(OSStatus)
}

/// Reads and writes `HomeArchiveCloudPairingRecord` in iCloud Keychain so an
/// OpenTrawl Mac archive and the user's iPhone (plus Share Extension) pair
/// automatically with zero manual tokens or QR codes, mirroring Agent Keyring's
/// iCloud Keychain pairing model.
public struct ICloudPairingStore: Sendable {
  public static let defaultSharedAccessGroupSuffix = "org.opentrawl.shared"
  public static let infoPlistSharedKeychainGroupKey = "OpenTrawlSharedKeychainGroup"
  public static let serviceIdentifier = "org.opentrawl.pairing"
  public static let accountIdentifier = "home-archive"

  private let sharedAccessGroupSuffix: String

  public init(sharedAccessGroupSuffix: String = ICloudPairingStore.defaultSharedAccessGroupSuffix) {
    self.sharedAccessGroupSuffix = sharedAccessGroupSuffix
  }

  public func read() -> HomeArchiveCloudPairingRecord? {
    if case .found(let record) = readResult() {
      return record
    }
    return nil
  }

  public func readResult() -> ICloudPairingReadResult {
    guard let accessGroup = resolvedSharedAccessGroup() else {
      return .unavailable(errSecMissingEntitlement)
    }
    var query = baseQuery(accessGroup: accessGroup)
    query[kSecReturnData as String] = true
    query[kSecMatchLimit as String] = kSecMatchLimitOne
    var result: CFTypeRef?
    let status = SecItemCopyMatching(query as CFDictionary, &result)
    if status == errSecItemNotFound {
      return .notFound
    }
    guard status == errSecSuccess else {
      return .unavailable(status)
    }
    guard let data = result as? Data,
      let record = try? JSONDecoder().decode(HomeArchiveCloudPairingRecord.self, from: data)
    else {
      return .notFound
    }
    return .found(record)
  }

  @discardableResult
  public func write(_ record: HomeArchiveCloudPairingRecord) -> OSStatus {
    guard let accessGroup = resolvedSharedAccessGroup() else {
      return errSecMissingEntitlement
    }
    guard let payload = try? JSONEncoder().encode(record) else {
      return errSecParam
    }
    let query = baseQuery(accessGroup: accessGroup)
    SecItemDelete(query as CFDictionary)
    var insertItem = query
    insertItem[kSecValueData as String] = payload
    insertItem[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
    return SecItemAdd(insertItem as CFDictionary, nil)
  }

  public func remove() {
    guard let accessGroup = resolvedSharedAccessGroup() else {
      return
    }
    SecItemDelete(baseQuery(accessGroup: accessGroup) as CFDictionary)
  }

  private func baseQuery(accessGroup: String) -> [String: Any] {
    [
      kSecClass as String: kSecClassGenericPassword,
      kSecUseDataProtectionKeychain as String: true,
      kSecAttrSynchronizable as String: true,
      kSecAttrAccessGroup as String: accessGroup,
      kSecAttrService as String: Self.serviceIdentifier,
      kSecAttrAccount as String: Self.accountIdentifier,
    ]
  }

  /// Resolves `<TeamID>.org.opentrawl.shared` at runtime without hardcoding any
  /// Apple Team ID in source code. On macOS, verifies that the running binary
  /// actually holds that shared group in its signed `keychain-access-groups`
  /// entitlement so unentitled builds fail cleanly without minting tokens.
  public func resolvedSharedAccessGroup() -> String? {
    #if os(macOS)
    let entitledGroups = Self.entitledKeychainAccessGroupsOnMacOS()
    guard !entitledGroups.isEmpty else {
      return nil
    }
    if let configured = Bundle.main.object(forInfoDictionaryKey: Self.infoPlistSharedKeychainGroupKey) as? String {
      let trimmed = configured.trimmingCharacters(in: .whitespacesAndNewlines)
      if !trimmed.isEmpty, Self.entitlements(entitledGroups, cover: trimmed) {
        return trimmed
      }
    }
    for group in entitledGroups where group.hasSuffix(".\(sharedAccessGroupSuffix)") {
      return group
    }
    return nil
    #else
    if let configured = Bundle.main.object(forInfoDictionaryKey: Self.infoPlistSharedKeychainGroupKey) as? String {
      let trimmed = configured.trimmingCharacters(in: .whitespacesAndNewlines)
      if !trimmed.isEmpty, trimmed.contains(".") {
        return trimmed
      }
    }
    let probeQuery: [String: Any] = [
      kSecClass as String: kSecClassGenericPassword,
      kSecUseDataProtectionKeychain as String: true,
      kSecAttrService as String: "org.opentrawl.access-group-probe",
      kSecAttrAccount as String: "prefix",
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
      let dotIndex = fullGroup.firstIndex(of: ".")
    else {
      return nil
    }
    let prefix = fullGroup[..<dotIndex]
    guard !prefix.isEmpty else { return nil }
    return "\(prefix).\(sharedAccessGroupSuffix)"
    #endif
  }

  #if os(macOS)
  private static func entitledKeychainAccessGroupsOnMacOS() -> [String] {
    guard let task = SecTaskCreateFromSelf(nil),
      let raw = SecTaskCopyValueForEntitlement(task, "keychain-access-groups" as CFString, nil)
    else {
      return []
    }
    return (raw as? [String]) ?? []
  }

  private static func entitlements(_ groups: [String], cover candidate: String) -> Bool {
    groups.contains { group in
      if group == candidate {
        return true
      }
      if group.hasSuffix("*") {
        return candidate.hasPrefix(String(group.dropLast()))
      }
      return false
    }
  }
  #endif
}
