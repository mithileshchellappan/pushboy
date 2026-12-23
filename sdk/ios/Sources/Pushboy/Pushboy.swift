import Foundation

public actor Pushboy {
    public nonisolated let installationId: UUID
    private let publicAppKey: String
    private let providerConfigId: UUID
    private let store: InstallationStore
    private let proof: BackendProof?
    private let transport: Transport
    private var state: InstallationState
    private var syncing: Task<Void, Error>?

    public init(
        publicAppKey: String, providerConfigId: UUID, storageDirectory: URL? = nil,
        proof: BackendProof? = nil, transport: @escaping Transport
    ) throws {
        guard publicAppKey.isNonBlank, publicAppKey.utf8.count <= 120, !providerConfigId.isZero else {
            throw PushboyError.invalidInput
        }
        let store = try InstallationStore(publicAppKey: publicAppKey, directory: storageDirectory)
        let state = try store.load()
        self.publicAppKey = publicAppKey
        self.providerConfigId = providerConfigId
        self.store = store
        self.state = state
        self.installationId = state.id
        self.proof = proof
        self.transport = transport
    }

    public var owner: Installation? { state.changingOwner ? nil : state.owner }
    public var isIdentified: Bool { owner != nil && state.ownerKind == .identified }
    public var isRevoked: Bool { state.revoked }
    public var registration: Registration? { state.registration }
    public var notificationPermission: NotificationPermission? { state.permission }
    public var pendingCount: Int { state.pending.count }

    public func identify(namespace: String, externalId: String) throws {
        guard namespace.isNonBlank, namespace.unicodeScalars.count <= 128, namespace.lowercased() != "legacy",
              externalId.isNonBlank, externalId.unicodeScalars.count <= 512 else {
            throw PushboyError.invalidInput
        }
        guard proof != nil else { throw PushboyError.proofRequired }
        try enqueue { $0.changeOwner(.identify(namespace: namespace, externalId: externalId)) }
    }

    public func logout() throws {
        try enqueue { $0.changeOwner(.logout) }
    }

    public func revoke() throws {
        if !state.revoked { try enqueue { $0.revoke() } }
    }

    public func setSubscription(_ topic: Topic, subscribed: Bool) throws {
        try enqueue { state in
            let id: String
            switch topic {
            case .publicTopic(let name):
                id = name
            case .privateTopic(let name):
                guard state.ownerKind == .identified, !state.changingOwner else { throw PushboyError.identificationRequired }
                guard proof != nil else { throw PushboyError.proofRequired }
                id = name
            }
            guard id.isNonBlank, id.unicodeScalars.count <= 128, id != ".", id != ".." else {
                throw PushboyError.invalidInput
            }
            state.pending.append(Pending(.membership(topic, subscribed: subscribed)))
        }
    }

    public func didRegisterForRemoteNotifications(deviceToken: Data, reconfirm: Bool = false) throws {
        guard (1...2048).contains(deviceToken.count) else { throw PushboyError.invalidInput }
        let token = deviceToken.map { String(format: "%02x", $0) }.joined()
        let endpoint = APNsEndpoint(providerConfigId: providerConfigId, token: token)
        try enqueue { state in
            if let last = state.lastRegistrationChange {
                if last.endpoint == endpoint { return }
            } else if !reconfirm, state.endpoint == endpoint, state.registration?.valid == true {
                return
            }
            state.pending.append(Pending(.register(endpoint)))
        }
    }

    public func invalidateRegistration() throws {
        try enqueue { state in
            if let last = state.lastRegistrationChange {
                guard last != .invalidateRegistration else { return }
            } else {
                guard state.registration?.valid == true else { return }
            }
            state.pending.append(Pending(.invalidateRegistration))
        }
    }

    public func updateNotificationPermission(_ permission: NotificationPermission) throws {
        try enqueue { state in
            let previous = state.pending.reversed().lazy.compactMap { item -> NotificationPermission? in
                if case .permission(let value) = item.operation { return value }
                return nil
            }.first
            if previous ?? state.permission != permission {
                state.pending.append(Pending(.permission(permission)))
            }
        }
    }

    private func enqueue(_ change: (inout InstallationState) throws -> Void) throws {
        guard !state.revoked else { throw PushboyError.revoked }
        var next = state
        try change(&next)
        try commit(next)
    }

    private func commit(_ next: InstallationState) throws {
        try store.save(next)
        state = next
    }

    public func sync() async throws {
        if let syncing { return try await syncing.value }
        let task = Task {
            defer { syncing = nil }
            try await drain()
        }
        syncing = task
        try await task.value
    }

    private func drain() async throws {
        var lastRetry: Operation?
        while let request = state.nextRequest(publicAppKey: publicAppKey) {
            if request.operation == .invalidateRegistration, state.registration?.valid != true {
                try enqueue { $0.pending.removeFirst() }
                continue
            }
            let response: Response
            do {
                var authorization: String?
                if request.operation.requiresProof {
                    guard let proof else { throw PushboyError.proofRequired }
                    let value = try await proof(request)
                    guard value.isNonBlank else { throw PushboyError.proofRequired }
                    guard state.pending.first?.id == request.operationId else { continue }
                    authorization = value
                }
                if case .identify = request.operation, !state.loginSent {
                    try enqueue { $0.loginSent = true }
                }
                response = try await transport(request, authorization)
            } catch {
                guard state.pending.first?.id == request.operationId else { continue }
                throw error
            }
            guard state.pending.first?.id == request.operationId else { continue }
            var next = state
            if case .ownershipConflict = response {
                try next.resolveOwnershipConflict()
                try commit(next)
                throw PushboyError.ownershipConflict
            }
            if case .registrationConflict(let current) = response {
                let retry = try next.resolveRegistrationConflict(current, for: request)
                try commit(next)
                if let retry, retry == lastRetry { throw PushboyError.registrationConflict }
                lastRetry = retry
                continue
            }
            try next.apply(response, to: request)
            try commit(next)
            if case .registration = response { lastRetry = nil }
            if request.operation == .invalidateRegistration { lastRetry = nil }
        }
    }
}

private extension String {
    var isNonBlank: Bool {
        !contains("\0") && !trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
    }
}
