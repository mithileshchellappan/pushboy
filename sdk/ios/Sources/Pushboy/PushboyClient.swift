import Foundation

public final class PushboyClient: Sendable {
    private let claim: FileClaim
    private let store: InstallationStore
    private let synchronizer: Synchronizer

    public init(publicAppKey: String, storageDirectory: URL? = nil, transport: @escaping Transport) throws {
        guard publicAppKey.isNonBlank, publicAppKey.utf8.count <= 120 else { throw PushboyError.invalidInput }
        let file = try InstallationStore.file(publicAppKey: publicAppKey, directory: storageDirectory)
        claim = try FileClaim(file)
        store = try InstallationStore(file)
        synchronizer = Synchronizer(publicAppKey: publicAppKey, store: store, transport: transport)
    }

    public var installationId: UUID { store.read(\.id) }
    public var owner: Installation? { store.read(\.owner) }
    public var isRevoked: Bool { store.read(\.revocation) != nil }
    public var pendingCount: Int { store.read(\.pending.count) }

    public func revoke() throws {
        try store.update { $0.revoke() }
    }

    public func startNewInstallation() throws {
        try store.update { state in
            guard state.revocation != nil, state.pending.isEmpty else { throw PushboyError.installationInUse }
            state = InstallationState()
        }
    }

    public func sync() async throws {
        try await synchronizer.sync()
    }
}

extension String {
    var isNonBlank: Bool {
        !contains("\0") && !trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }
}
