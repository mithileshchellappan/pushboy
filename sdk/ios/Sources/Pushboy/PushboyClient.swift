import Foundation

public final class PushboyClient: Sendable {
    private let providerConfigId: UUID
    private let hasProof: Bool
    private let claim: FileClaim
    private let store: InstallationStore
    private let synchronizer: Synchronizer

    public convenience init(
        publicAppKey: String, providerConfigId: UUID, storageDirectory: URL? = nil,
        proof: BackendProof? = nil, transport: @escaping Transport
    ) throws {
        try self.init(
            publicAppKey: publicAppKey, providerConfigId: providerConfigId, storageDirectory: storageDirectory,
            sleep: { try await Task.sleep(nanoseconds: UInt64($0 * 1_000_000_000)) }, wakeUps: { AppWakeUps($0) },
            proof: proof, transport: transport
        )
    }

    init(
        publicAppKey: String, providerConfigId: UUID, storageDirectory: URL?,
        sleep: @escaping Sleep, wakeUps: @escaping WakeUps, proof: BackendProof?, transport: @escaping Transport
    ) throws {
        guard publicAppKey.isNonBlank, publicAppKey.utf8.count <= 120 else { throw PushboyError.invalidInput }
        let file = try InstallationStore.file(publicAppKey: publicAppKey, directory: storageDirectory)
        claim = try FileClaim(file)
        store = try InstallationStore(file)
        self.providerConfigId = providerConfigId
        hasProof = proof != nil
        synchronizer = Synchronizer(
            publicAppKey: publicAppKey, store: store, sleep: sleep, wakeUps: wakeUps, proof: proof, transport: transport
        )
    }

    deinit {
        store.close()
    }

    public var installationId: UUID { store.read(\.id) }
    public var owner: Installation? { store.read(\.confirmedOwner) }
    public var isIdentified: Bool { store.read(\.isIdentified) }
    public var isRevoked: Bool { store.read(\.revocation) != nil }
    public var registration: Registration? { store.read(\.registration) }
    public var notificationPermission: NotificationPermission? { store.read(\.permission) }
    public var pendingCount: Int { store.read(\.pending.count) }

    public func identify(namespace: String, externalId: String) throws {
        guard namespace.isNonBlank, namespace.unicodeScalars.count <= 128, namespace.lowercased() != "legacy",
              externalId.isNonBlank, externalId.unicodeScalars.count <= 512 else {
            throw PushboyError.invalidInput
        }
        guard hasProof else { throw PushboyError.proofRequired }
        try change { $0.changeOwner(.identify(namespace: namespace, externalId: externalId)) }
    }

    public func logout() throws {
        try change { $0.changeOwner(.logout) }
    }

    public func setSubscription(_ topic: Topic, subscribed: Bool) throws {
        try change { state in
            let id: String
            switch topic {
            case .publicTopic(let name): id = name
            case .privateTopic(let name):
                guard state.isIdentified else { throw PushboyError.identificationRequired }
                guard hasProof else { throw PushboyError.proofRequired }
                id = name
            }
            guard id.isNonBlank, id.unicodeScalars.count <= 128, id != ".", id != ".." else {
                throw PushboyError.invalidInput
            }
            state.setMembership(topic, subscribed: subscribed)
        }
    }

    public func didRegisterForRemoteNotifications(deviceToken: Data) throws {
        guard (1...2048).contains(deviceToken.count) else { throw PushboyError.invalidInput }
        let token = deviceToken.map { String(format: "%02x", $0) }.joined()
        let endpoint = APNsEndpoint(providerConfigId: providerConfigId, token: token)
        try change { $0.register(endpoint) }
    }

    public func invalidateRegistration() throws {
        try change { $0.invalidateRegistration() }
    }

    public func updateNotificationPermission(_ permission: NotificationPermission) throws {
        try change { $0.updatePermission(permission) }
    }

    public func revoke() throws {
        try update { $0.revoke() }
    }

    public func startNewInstallation() throws {
        try update { state in
            guard state.revocation != nil, state.pending.isEmpty else { throw PushboyError.installationInUse }
            state = InstallationState()
        }
    }

    public func sync() async throws {
        try await synchronizer.sync()
    }

    public func syncAutomatically(onError: @escaping @Sendable (any Error) -> Void = { _ in }) {
        let report: @Sendable (any Error) -> Void = { [weak self] error in
            if self != nil { onError(error) }
        }
        Task { [synchronizer] in await synchronizer.syncAutomatically(onError: report) }
    }

    private func change(_ body: (inout InstallationState) throws -> Void) throws {
        try update { state in
            guard state.revocation == nil else { throw PushboyError.revoked }
            try body(&state)
        }
    }

    private func update(_ body: (inout InstallationState) throws -> Void) throws {
        try store.update(body)
        Task { [synchronizer] in await synchronizer.wake() }
    }
}

extension String {
    var isNonBlank: Bool {
        !contains("\0") && !trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }
}
