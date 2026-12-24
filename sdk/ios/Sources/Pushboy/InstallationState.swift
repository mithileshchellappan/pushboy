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
    case retrying(InstallationOperation, PushboyError)
    case failed(PushboyError)
}

struct InstallationState: Codable, Equatable {
    let id: UUID
    var owner: Installation?
    var ownership: InstallationOperation?
    var revoked = false
    var permission: NotificationPermission?
    var registration: Registration?
    var endpoint: APNsEndpoint?
    var confirmedThisLaunch = false
    var pending = [Pending(.enroll)]
    var loginSent = false

    init() {
        id = UUID()
    }

    var confirmedOwner: Installation? {
        pending.contains { $0.operation.changesOwner && $0.operation != ownership } ? nil : owner
    }

    var isIdentified: Bool {
        confirmedOwner != nil && ownership?.isIdentify == true
    }

    private var requestedOwner: InstallationOperation? {
        pending.last { $0.operation.changesOwner }?.operation
    }

    private var requestedRegistration: InstallationOperation? {
        pending.last { $0.operation.changesRegistration }?.operation
    }

    mutating func changeOwner(_ operation: InstallationOperation) {
        guard requestedOwner != operation else { return }
        if let login = pending.firstIndex(where: \.operation.isIdentify) {
            pending[login...].removeAll { $0.operation.isIdentify || $0.operation.topic != nil }
        }
        if ownership?.isIdentify == true, operation != ownership { discardMembershipsOfCurrentOwner() }
        if loginSent {
            loginSent = false
            refreshOwner()
        }
        if requestedOwner != operation { pending.append(Pending(operation)) }
    }

    mutating func setMembership(_ topic: Topic, subscribed: Bool) {
        let operation = InstallationOperation.membership(topic, subscribed: subscribed)
        let latest = pending.last { $0.operation.topic == topic || $0.operation.changesOwner }
        if latest?.operation != operation { pending.append(Pending(operation)) }
    }

    mutating func register(_ endpoint: APNsEndpoint) {
        let isConfirmed = confirmedThisLaunch && self.endpoint == endpoint && registration?.valid == true
        let isRequested = requestedRegistration.map { $0.endpoint == endpoint }
        if !(isRequested ?? isConfirmed) { pending.append(Pending(.register(endpoint))) }
    }

    mutating func invalidateRegistration() {
        if requestedRegistration != .invalidateRegistration { pending.append(Pending(.invalidateRegistration)) }
    }

    mutating func updatePermission(_ permission: NotificationPermission) {
        let requested = pending.last(where: \.operation.isPermission)?.operation
        let current = requested ?? self.permission.map(InstallationOperation.permission)
        if current != .permission(permission) { pending.append(Pending(.permission(permission))) }
    }

    mutating func revoke() {
        clear()
        pending = [Pending(.revoke)]
    }

    private mutating func clear() {
        owner = nil
        ownership = nil
        permission = nil
        registration = nil
        endpoint = nil
        loginSent = false
        revoked = true
        pending = []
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

    mutating func apply(_ response: Response, to request: Request) throws -> Outcome {
        let operation = request.operation
        if case .rejected = response, operation.mustComplete { return .failed(.rejected(operation)) }
        pending.removeAll { $0.id == request.operationId }
        if operation.isIdentify { loginSent = false }

        switch (operation, response) {
        case (_, .revoked):
            clear()
            return operation == .revoke ? .settled : .failed(.revoked)
        case (_, .rejected):
            if operation.isIdentify { discardMembershipsOfCurrentOwner() }
            return .failed(.rejected(operation))
        case (.revoke, .accepted), (.membership, .accepted):
            return .settled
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
        case (.identify, .ownershipConflict), (.membership, .ownershipConflict):
            discardMembershipsOfCurrentOwner()
            refreshOwner()
            return .failed(.ownershipConflict)
        case (.logout, .ownershipConflict):
            pending.insert(Pending(.logout), at: 0)
            refreshOwner()
            return .retrying(.logout, .ownershipConflict)
        case (.claim, .ownershipConflict), (.invalidateRegistration, .ownershipConflict):
            return retryRegistration(request)
        case (_, .registrationConflict(let current)) where operation.changesRegistration:
            guard current?.isWellFormed != false else { break }
            if current?.id != registration?.id { endpoint = nil }
            registration = current
            return retryRegistration(request)
        case (.register(let endpoint), .bound(let source)):
            guard !source.registrationId.isZero, source.registrationId != registration?.id,
                  source.registrationVersion > 0, source.ownershipVersion > 0 else { break }
            if requestedRegistration == nil { pending.insert(Pending(.claim(endpoint, source)), at: 0) }
            return .settled
        case (.register(let endpoint), .registration(let result)), (.claim(let endpoint, _), .registration(let result)):
            guard result.isWellFormed, result.providerConfigId == endpoint.providerConfigId,
                  result.registrationVersion - 1 == request.expectedRegistrationVersion,
                  self.endpoint == nil || (self.endpoint == endpoint) == (registration?.id == result.id) else { break }
            registration = result
            self.endpoint = endpoint
            confirmedThisLaunch = true
            return .settled
        default:
            break
        }
        throw PushboyError.invalidResponse
    }

    private mutating func adoptOwner(_ result: Installation, after operation: InstallationOperation) throws -> Outcome {
        guard result.id == id, !result.uid.isZero, result.ownershipVersion > 0 else {
            throw PushboyError.invalidResponse
        }
        let previous = owner
        let isNext = result.ownershipVersion - 1 == previous?.ownershipVersion
        owner = result
        switch operation {
        case .identify where isNext || ownership != .logout && result == previous:
            ownership = operation
        case .logout where isNext && (ownership == nil || (result.uid == previous?.uid) == (ownership == .logout)):
            ownership = operation
        case .enroll, .refresh, .permission:
            if case .permission(let value) = operation { permission = value }
            guard ownership != nil, result != previous else { break }
            ownership = nil
            discardMembershipsOfCurrentOwner()
            if requestedOwner == nil { return .failed(.ownershipConflict) }
        default:
            throw PushboyError.invalidResponse
        }
        return .settled
    }

    private mutating func retryRegistration(_ request: Request) -> Outcome {
        guard requestedRegistration == nil else { return .settled }
        let retry = request.operation.endpoint.map(InstallationOperation.register) ?? .invalidateRegistration
        pending.append(Pending(retry))
        if request.expectedOwnershipVersion != nil { pending.insert(Pending(.refresh), at: 0) }
        return .retrying(retry, .registrationConflict)
    }

    private mutating func refreshOwner() {
        owner = nil
        ownership = nil
        pending.insert(Pending(.refresh), at: 0)
    }

    private mutating func discardMembershipsOfCurrentOwner() {
        let end = pending.firstIndex(where: \.operation.changesOwner) ?? pending.endIndex
        pending[..<end].removeAll { $0.operation.topic != nil }
    }
}

extension Registration {
    var isWellFormed: Bool {
        !id.isZero && !providerConfigId.isZero && provider == "apns" && registrationVersion > 0
    }
}

extension UUID {
    var isZero: Bool { uuidString == "00000000-0000-0000-0000-000000000000" }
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
