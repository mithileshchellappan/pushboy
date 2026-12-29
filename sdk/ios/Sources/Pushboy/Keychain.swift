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
        let items = try find([kSecMatchLimit: kSecMatchLimitAll, kSecReturnAttributes: true]) as? [[CFString: Any]] ?? []
        return try items.compactMap {
            guard let account = $0[kSecAttrAccount] as? String, let id = UUID(uuidString: account),
                  let created = $0[kSecAttrCreationDate] as? Date,
                  let secret = try find([kSecAttrAccount: account, kSecReturnData: true]) as? Data else { return nil }
            return Credential(installationId: id, secret: String(decoding: secret, as: UTF8.self), created: created)
        }
    }

    func add(_ secret: String, for installationId: UUID) throws {
        try check(SecItemAdd(item([
            kSecAttrAccount: installationId.uuidString, kSecValueData: Data(secret.utf8),
            kSecAttrAccessible: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        ]), nil))
    }

    private func find(_ query: [CFString: Any]) throws -> CFTypeRef? {
        var found: CFTypeRef?
        let status = SecItemCopyMatching(item(query), &found)
        if status != errSecItemNotFound { try check(status) }
        return found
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
