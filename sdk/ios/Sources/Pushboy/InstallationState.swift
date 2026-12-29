import Foundation

struct Pending: Codable, Equatable {
    let id: UUID
    let operation: InstallationOperation

    init(_ operation: InstallationOperation) {
        id = UUID()
        self.operation = operation
    }
}

enum Outcome {
    case settled
    case retrying(PushboyError)
    case failed(PushboyError)
}

enum Revocation: String, Codable {
    case byHost, byServer
}

struct InstallationState: Codable, Equatable {
    let id: UUID
    var owner: Installation?
    var ownership: InstallationOperation?
    var sentLogin: UUID?
    var revocation: Revocation?
    var permission: NotificationPermission?
    var confirmedPermission: NotificationPermission?
    var registration: Registration?
    var confirmedEndpoint: APNsEndpoint?
    var pending = [Pending(.enroll)]

    init(id: UUID = UUID()) {
        self.id = id
    }

    var confirmedOwner: Installation? {
        pending.contains { $0.operation == .logout || $0.operation.isIdentify && $0.operation != ownership } ? nil : owner
    }

    var isIdentified: Bool {
        confirmedOwner != nil && ownership?.isIdentify == true
    }

    func isOvertaken(_ request: Request) -> Bool {
        let isPending = pending.contains { $0.id == request.operationId }
        return !isPending || confirmedOwner == nil && !request.operation.concernsAccount
    }

    private var requestedOwner: InstallationOperation? {
        pending.last { $0.operation.changesOwner }?.operation
    }

    private var requestedRegistration: InstallationOperation? {
        pending.last { $0.operation.changesRegistration }?.operation
    }

    mutating func dropChanges(unless isSupported: (InstallationOperation) -> Bool) {
        let dropsLogout = pending.contains { $0.operation == .logout } && !isSupported(.logout)
        pending.removeAll { !isSupported($0.operation) }
        if dropsLogout, owner != nil { refreshOwner() }
    }

    mutating func changeOwner(_ operation: InstallationOperation) {
        guard requestedOwner != operation else { return }
        let isLoginSent = pending.contains { $0.id == sentLogin }
        if let login = pending.firstIndex(where: \.operation.isIdentify) {
            pending[login...].removeAll { $0.operation.isIdentify || $0.operation.topic != nil }
        }
        let leavesAccount = ownership?.isIdentify == true && operation != ownership
        if leavesAccount { discardMembershipsOfCurrentOwner() }
        if isLoginSent { abandonLogin() }
        if leavesAccount, requestedOwner == nil { pending.append(Pending(.logout)) }
        if requestedOwner != operation { pending.append(Pending(operation)) }
    }

    mutating func setMembership(_ topic: Topic, subscribed: Bool) {
        let operation = InstallationOperation.membership(topic, subscribed: subscribed)
        let latest = pending.last { $0.operation.topic == topic || $0.operation.changesOwner }
        if latest?.operation != operation { pending.append(Pending(operation)) }
    }

    mutating func register(_ endpoint: APNsEndpoint) {
        if requestedRegistration == nil, confirmedEndpoint == endpoint { return }
        pending.removeAll { $0.operation == .invalidateRegistration }
        if requestedRegistration?.endpoint != endpoint { pending.append(Pending(.register(endpoint))) }
    }

    mutating func invalidateRegistration() {
        if requestedRegistration != .invalidateRegistration { pending.append(Pending(.invalidateRegistration)) }
    }

    mutating func updatePermission(_ permission: NotificationPermission) {
        let requested = pending.last(where: \.operation.isPermission)?.operation
        let current = requested ?? confirmedPermission.map(InstallationOperation.permission)
        if current != .permission(permission) { pending.append(Pending(.permission(permission))) }
    }

    mutating func revoke() {
        guard revocation != .byHost else { return }
        retire(.byHost, pending: revocation == nil ? [Pending(.revoke)] : [])
    }

    private mutating func retire(_ revocation: Revocation, pending: [Pending]) {
        self = InstallationState(id: id)
        self.revocation = revocation
        self.pending = pending
    }

    mutating func nextRequest(publicAppKey: String) -> Request? {
        if registration?.valid != true, let next = pending.firstIndex(where: \.operation.changesRegistration),
           pending[next].operation == .invalidateRegistration { pending.remove(at: next) }
        guard let next = pending.first(where: \.operation.concernsAccount) ?? pending.first else { return nil }
        let isPush = next.operation.changesRegistration
        return Request(
            publicAppKey: publicAppKey, installationId: id, operationId: next.id,
            operation: next.operation, owner: owner,
            expectedRegistrationId: isPush ? registration?.id : nil,
            expectedRegistrationVersion: isPush ? registration?.registrationVersion ?? 0 : nil
        )
    }

    mutating func willSend(_ request: Request) {
        if request.operation.isIdentify { sentLogin = request.operationId }
    }

    mutating func apply(_ response: Response, to request: Request) throws -> Outcome {
        let operation = request.operation
        if case .rejected = response, operation.mustComplete || isOvertaken(request) { throw PushboyError.rejected(operation) }
        pending.removeAll { $0.id == request.operationId }
        if operation.changesRegistration { confirmedEndpoint = nil }

        switch (operation, response) {
        case (.revoke, .accepted), (.revoke, .revoked), (.membership, .accepted):
            return .settled
        case (_, .revoked):
            retire(.byServer, pending: [])
            return .settled
        case (_, .rejected):
            if operation.isIdentify, operation != ownership {
                discardMembershipsOfCurrentOwner()
                if request.operationId == sentLogin || ownership != .logout { abandonLogin() }
            }
            return .failed(.rejected(operation))
        case (.invalidateRegistration, .accepted):
            registration = registration.map {
                Registration(
                    id: $0.id, providerConfigId: $0.providerConfigId, provider: $0.provider,
                    registrationVersion: $0.registrationVersion, valid: false
                )
            }
            return .settled
        case (_, .installation(let result)):
            return try adoptOwner(result, after: operation)
        case (.identify, .ownershipConflict) where operation == ownership:
            pending.insert(Pending(.refresh), at: 0)
            return .settled
        case (.identify, .ownershipConflict), (.membership, .ownershipConflict):
            discardMembershipsOfCurrentOwner()
            refreshOwner()
            return .failed(.ownershipConflict)
        case (.logout, .ownershipConflict):
            pending.insert(Pending(.logout), at: 0)
            refreshOwner()
            return .retrying(.ownershipConflict)
        case (_, .registrationConflict(let current)) where operation.changesRegistration:
            registration = current
            return retryRegistration(request)
        case (.register(let endpoint), .bound(let source)):
            followUp(with: .claim(endpoint, source))
            return .settled
        case (.register(let endpoint), .registration(let result)), (.claim(let endpoint, _), .registration(let result)):
            guard result.provider == "apns", result.providerConfigId == endpoint.providerConfigId,
                  result.registrationVersion - 1 == request.expectedRegistrationVersion else {
                throw PushboyError.invalidResponse
            }
            registration = result
            confirmedEndpoint = endpoint
            return result.valid ? .settled : retryRegistration(request)
        default:
            throw PushboyError.invalidResponse
        }
    }

    private mutating func adoptOwner(_ result: Installation, after operation: InstallationOperation) throws -> Outcome {
        guard result.id == id else { throw PushboyError.invalidResponse }
        let previous = owner
        let isNext = result.ownershipVersion - 1 == previous?.ownershipVersion
        owner = result
        switch operation {
        case .identify where isNext || ownership != .logout && result == previous:
            ownership = operation
        case .logout where isNext && (ownership?.isIdentify != true || result.uid != previous?.uid):
            ownership = operation
        case .enroll, .refresh, .permission:
            if case .permission(let value) = operation { (permission, confirmedPermission) = (value, value) }
            guard ownership != nil, result != previous else { break }
            ownership = nil
            if discardMembershipsOfCurrentOwner() || requestedOwner == nil { return .failed(.ownershipConflict) }
        default:
            throw PushboyError.invalidResponse
        }
        return .settled
    }

    private mutating func retryRegistration(_ request: Request) -> Outcome {
        let retry = request.operation.endpoint.map(InstallationOperation.register) ?? .invalidateRegistration
        guard followUp(with: retry) else { return .settled }
        if request.expectedOwnershipVersion != nil { pending.insert(Pending(.refresh), at: 0) }
        return confirmedOwner == nil ? .settled : .retrying(.registrationConflict)
    }

    @discardableResult
    private mutating func followUp(with operation: InstallationOperation) -> Bool {
        guard !pending.contains(where: { $0.operation.endpoint != nil }) else { return false }
        let invalidation = pending.firstIndex(where: \.operation.changesRegistration).map { pending.remove(at: $0) }
        pending += [Pending(operation), invalidation].compactMap { $0 }
        return true
    }

    private mutating func abandonLogin() {
        refreshOwner()
        pending.append(Pending(.logout))
    }

    private mutating func refreshOwner() {
        owner = nil
        ownership = nil
        pending.insert(Pending(.refresh), at: 0)
    }

    @discardableResult
    private mutating func discardMembershipsOfCurrentOwner() -> Bool {
        let count = pending.count
        let end = pending.firstIndex(where: \.operation.changesOwner) ?? pending.endIndex
        pending[..<end].removeAll { $0.operation.topic != nil }
        return pending.count < count
    }
}

extension InstallationOperation {
    var isIdentify: Bool {
        if case .identify = self { true } else { false }
    }

    var isPermission: Bool {
        if case .permission = self { true } else { false }
    }

    var changesOwner: Bool { isIdentify || self == .logout }

    var changesRegistration: Bool { endpoint != nil || self == .invalidateRegistration }

    var concernsAccount: Bool { !changesRegistration && !isPermission }

    var endpoint: APNsEndpoint? {
        switch self {
        case .register(let endpoint), .claim(let endpoint, _): endpoint
        default: nil
        }
    }

    var topic: Topic? {
        if case .membership(let topic, _) = self { topic } else { nil }
    }

    var requiresProof: Bool {
        switch self {
        case .identify, .membership(.privateTopic, _): true
        default: false
        }
    }

    var mustComplete: Bool {
        switch self {
        case .enroll, .refresh, .logout, .revoke: true
        default: false
        }
    }
}
