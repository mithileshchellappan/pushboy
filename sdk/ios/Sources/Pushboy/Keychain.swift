#if os(iOS) || os(macOS)
import Foundation
import Security

struct Credential: Sendable {
    let installationId: UUID
    let secret: String
    let created: Date
}

protocol CredentialStore: Sendable {
    func read() throws -> [Credential]
    func add(_ secret: String, for installationId: UUID) throws
}

struct Keychain: CredentialStore {
    let service: String

    func read() throws -> [Credential] {
        var found: CFTypeRef?
        let query = [kSecMatchLimit: kSecMatchLimitAll, kSecReturnAttributes: true, kSecReturnData: true] as [CFString: Any]
        let status = SecItemCopyMatching(item(query), &found)
        if status == errSecItemNotFound { return [] }
        try check(status)
        return (found as? [[CFString: Any]] ?? []).compactMap {
            guard let id = ($0[kSecAttrAccount] as? String).flatMap(UUID.init), let secret = $0[kSecValueData] as? Data,
                  let created = $0[kSecAttrCreationDate] as? Date else { return nil }
            return Credential(installationId: id, secret: String(decoding: secret, as: UTF8.self), created: created)
        }
    }

    func add(_ secret: String, for installationId: UUID) throws {
        try check(SecItemAdd(item([
            kSecAttrAccount: installationId.uuidString, kSecValueData: Data(secret.utf8),
            kSecAttrAccessible: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        ]), nil))
    }

    private func item(_ attributes: [CFString: Any]) -> CFDictionary {
        attributes.merging([
            kSecClass: kSecClassGenericPassword, kSecAttrService: service, kSecUseDataProtectionKeychain: true
        ]) { $1 } as CFDictionary
    }

    private func check(_ status: OSStatus) throws {
        if status != errSecSuccess { throw NSError(domain: NSOSStatusErrorDomain, code: Int(status)) }
    }
}
#endif
