import Foundation

public final class PushboyClient: Sendable {
    private let providerConfigId: UUID
    private let supports: @Sendable (InstallationOperation) -> Bool
    private let hasProof: Bool
    private let claim: FileClaim
    private let store: InstallationStore
    private let synchronizer: Synchronizer

    /// Opens the saved state of this installation, or creates it at the first launch. Nothing is sent yet.
    ///
    /// Create one client per app key at launch and keep it for as long as the app runs. A client that is released
    /// stops. Each change is saved on the device before its method returns. ``syncAutomatically(onError:)`` or
    /// ``sync()`` sends it.
    ///
    /// `proof` and `transport` each have 30 seconds to answer. Do not block their thread or call ``sync()`` in them.
    /// When the time is up, or when a newer login or logout replaces the request, their task is cancelled. Stop the
    /// request then, as the async methods of `URLSession` do. Otherwise an old change can arrive after a newer one.
    ///
    /// - Parameters:
    ///   - publicAppKey: The public key of your app in Pushboy. Never put a server key in an app.
    ///   - providerConfigId: The ID of your app's APNs provider route in Pushboy.
    ///   - storageDirectory: The folder for the saved state, or `nil` for Application Support. Do not share it with an
    ///     app extension.
    ///   - proof: Asks your backend to approve the login or private topic change in the request. Return `nil` if the
    ///     backend refuses for good. Throw if a later attempt could succeed.
    ///   - transport: Sends the request to Pushboy and returns the answer. Throw if the outcome is unknown or a later
    ///     attempt could succeed.
    /// - Throws: ``PushboyError/installationInUse`` while another client uses the same app key,
    ///   ``PushboyError/invalidInput`` if the key is blank or longer than 120 bytes, or a file error, for example while
    ///   the phone has not been unlocked since a restart.
    public convenience init(
        publicAppKey: String, providerConfigId: UUID, storageDirectory: URL? = nil,
        proof: BackendProof? = nil, transport: @escaping Transport
    ) throws {
        try self.init(
            publicAppKey: publicAppKey, providerConfigId: providerConfigId, storageDirectory: storageDirectory,
            supports: { _ in true }, proof: proof, transport: transport
        )
    }

    init(
        publicAppKey: String, providerConfigId: UUID, storageDirectory: URL?,
        sleep: @escaping Sleep = { try await Task.sleep(nanoseconds: UInt64($0 * 1_000_000_000)) },
        wakeUps: @escaping WakeUps = { AppWakeUps($0) },
        supports: @escaping @Sendable (InstallationOperation) -> Bool, proof: BackendProof?, transport: @escaping Transport
    ) throws {
        guard publicAppKey.isNonBlank, publicAppKey.utf8.count <= 120 else { throw PushboyError.invalidInput }
        let file = try InstallationStore.file(publicAppKey: publicAppKey, directory: storageDirectory)
        claim = try FileClaim(file)
        store = try InstallationStore(file)
        try store.update { $0.pending.removeAll { !supports($0.operation) } }
        self.providerConfigId = providerConfigId
        self.supports = supports
        hasProof = proof != nil
        synchronizer = Synchronizer(
            publicAppKey: publicAppKey, store: store, sleep: sleep, wakeUps: wakeUps, proof: proof, transport: transport
        )
    }

    deinit {
        store.close()
        Task { [synchronizer] in await synchronizer.stop() }
    }

    public var installationId: UUID { store.read(\.id) }
    public var owner: Installation? { store.read(\.confirmedOwner) }
    public var isIdentified: Bool { store.read(\.isIdentified) }
    public var isRevoked: Bool { store.read(\.revocation) != nil }
    public var registration: Registration? { store.read(\.registration) }
    public var notificationPermission: NotificationPermission? { store.read(\.permission) }
    public var pendingCount: Int { store.read(\.pending.count) }

    /// Signs the installation in to an account. The latest call of this method or ``logout()`` wins.
    ///
    /// `proof` has to approve the login. Until it is approved or refused, the device token and all other changes wait
    /// too. A refused login leaves the installation signed out, unless it repeats the current account.
    ///
    /// If another account is signed in, it is signed out first, even if the new login has to wait. The client does not
    /// know about an account that your backend assigned itself, so call ``logout()`` first in that case. Call
    /// ``sync()`` afterwards if the change should not wait for the pause after an earlier error.
    ///
    /// - Parameters:
    ///   - namespace: Tells apart IDs from different systems, for example `store`. At most 128 Unicode scalars and not
    ///     `legacy`.
    ///   - externalId: The ID of the account in your system. At most 512 Unicode scalars.
    /// - Throws: ``PushboyError/invalidInput``, ``PushboyError/proofRequired`` if the client has no `proof`,
    ///   ``PushboyError/revoked`` if the installation is revoked, or a file error.
    public func identify(namespace: String, externalId: String) throws {
        guard namespace.isNonBlank, namespace.unicodeScalars.count <= 128, namespace.lowercased() != "legacy",
              externalId.isNonBlank, externalId.unicodeScalars.count <= 512 else {
            throw PushboyError.invalidInput
        }
        guard hasProof else { throw PushboyError.proofRequired }
        try change { $0.changeOwner(.identify(namespace: namespace, externalId: externalId)) }
    }

    /// Signs the installation out, so that it no longer receives the notifications of the account.
    ///
    /// The unsent topic changes of the account are dropped. Call ``sync()`` afterwards if the logout should not wait
    /// for the pause after an earlier error.
    ///
    /// - Throws: ``PushboyError/unsupported`` if the client was created with `apiURL`, ``PushboyError/revoked`` if the
    ///   installation is revoked, or a file error.
    public func logout() throws {
        try change { $0.changeOwner(.logout) }
    }

    /// Subscribes to a topic or unsubscribes from it. A private topic needs a confirmed login, see ``isIdentified``,
    /// and approval from `proof`.
    ///
    /// Topics belong to the account or guest, not to the phone. A change applies to all phones of the account, and the
    /// topics of a guest do not carry over to an account that already exists.
    ///
    /// An unsent change is dropped without an error of its own if the app leaves the account, if the login before it is
    /// refused, or if the account was changed outside this app.
    ///
    /// - Parameters:
    ///   - topic: The public or private topic. Its name has at most 128 Unicode scalars.
    ///   - subscribed: `true` to subscribe, `false` to unsubscribe.
    /// - Throws: ``PushboyError/invalidInput``, ``PushboyError/identificationRequired`` for a private topic without a
    ///   confirmed login, ``PushboyError/proofRequired`` for a private topic if the client has no `proof`,
    ///   ``PushboyError/unsupported`` if the client was created with `apiURL`, ``PushboyError/revoked`` if the
    ///   installation is revoked, or a file error.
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

    /// Turns push on with the token from APNs.
    ///
    /// Call `registerForRemoteNotifications()` on every launch and pass on the token that your app delegate receives.
    /// The token does not depend on notification permission.
    ///
    /// - Throws: ``PushboyError/invalidInput`` if the token is empty or longer than 2,048 bytes,
    ///   ``PushboyError/revoked`` if the installation is revoked, or a file error.
    public func didRegisterForRemoteNotifications(deviceToken: Data) throws {
        guard (1...2048).contains(deviceToken.count) else { throw PushboyError.invalidInput }
        let token = deviceToken.map { String(format: "%02x", $0) }.joined()
        let endpoint = APNsEndpoint(providerConfigId: providerConfigId, token: token)
        try change { $0.register(endpoint) }
    }

    /// Turns push off until ``didRegisterForRemoteNotifications(deviceToken:)`` receives a token again.
    ///
    /// An app that keeps push off must not pass the token at its next launch.
    ///
    /// - Throws: ``PushboyError/unsupported`` if the client was created with `apiURL`, ``PushboyError/revoked`` if the
    ///   installation is revoked, or a file error.
    public func invalidateRegistration() throws {
        try change { $0.invalidateRegistration() }
    }

    /// Reports whether the user allows notifications. Call it on every launch and when the permission changes.
    ///
    /// - Throws: ``PushboyError/unsupported`` if the client was created with `apiURL`, ``PushboyError/revoked`` if the
    ///   installation is revoked, or a file error.
    public func updateNotificationPermission(_ permission: NotificationPermission) throws {
        try change { $0.updatePermission(permission) }
    }

    /// Retires the installation for good and drops its other unsent changes.
    ///
    /// After the revocation has been sent, ``startNewInstallation()`` enrolls the app again.
    ///
    /// - Throws: ``PushboyError/unsupported`` if the client was created with `apiURL`, or a file error.
    public func revoke() throws {
        try update { $0.revoke() }
    }

    /// Replaces a revoked installation with a new one. Set the token, account, permission and topics again afterwards.
    ///
    /// - Throws: ``PushboyError/installationInUse`` if the installation is not revoked or its revocation has not been
    ///   sent yet, or a file error.
    public func startNewInstallation() throws {
        try update { state in
            guard state.revocation != nil, state.pending.isEmpty else { throw PushboyError.installationInUse }
            state = InstallationState()
        }
    }

    /// Sends the saved changes now and waits for the result. Call it after a change that should not wait, such as a
    /// logout.
    ///
    /// Without ``syncAutomatically(onError:)`` it stops at the first error and keeps the remaining changes for the next
    /// call. Overlapping calls share one run and its result. Do not call it in `proof`, `transport` or the closure of
    /// ``syncAutomatically(onError:)``.
    ///
    /// - Throws: The first error, for example ``PushboyError/rejected(_:)`` for a refused change.
    public func sync() async throws {
        try await synchronizer.sync()
    }

    /// Sends the saved changes now, after every further change, when the app enters the foreground and when the network
    /// returns or changes.
    ///
    /// Call it once at launch, or after the user has agreed if your app asks for consent. After an error the client
    /// waits before the next attempt: 1 second at first, then twice as long each time, up to 1 minute. Entering the
    /// foreground, a new network or a call of ``sync()`` ends the wait early.
    ///
    /// - Parameter onError: Receives every error on a background thread. Capture the client weakly, because it keeps
    ///   the closure. Do not call ``sync()`` in it, because that would skip the pause.
    public func syncAutomatically(onError: @escaping @Sendable (any Error) -> Void) {
        Task { [synchronizer] in await synchronizer.syncAutomatically(onError: onError) }
    }

    private func change(_ body: (inout InstallationState) throws -> Void) throws {
        try update { state in
            guard state.revocation == nil else { throw PushboyError.revoked }
            try body(&state)
        }
    }

    private func update(_ body: (inout InstallationState) throws -> Void) throws {
        try store.update { state in
            try body(&state)
            guard state.pending.allSatisfy({ supports($0.operation) }) else { throw PushboyError.unsupported }
        }
        Task { [synchronizer] in await synchronizer.sendChanges() }
    }
}

extension String {
    var isNonBlank: Bool {
        !contains("\0") && !trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }
}
