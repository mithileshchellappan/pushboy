import Foundation

extension UUID {
    var isZero: Bool {
        uuidString == "00000000-0000-0000-0000-000000000000"
    }
}

struct Pending: Codable {
    let id: UUID
    let operation: Operation

    init(_ operation: Operation) {
        id = UUID()
        self.operation = operation
    }
}

struct InstallationState: Codable {
    enum OwnerKind: String, Codable {
        case anonymous, identified, unknown
    }

    let id: UUID
    var owner: Installation?
    var ownerKind = OwnerKind.anonymous
    var revoked = false
    var permission: NotificationPermission?
    var registration: Registration?
    var endpoint: APNsEndpoint?
    var pending = [Pending(.enroll)]
    var loginSent = false

    init() {
        id = UUID()
    }

    var changingOwner: Bool {
        pending.contains {
            switch $0.operation {
            case .identify, .logout, .refresh: true
            default: false
            }
        }
    }

    var lastRegistrationChange: Operation? {
        pending.last { $0.operation.changesRegistration }?.operation
    }

    mutating func changeOwner(_ operation: Operation) {
        pending.removeAll {
            switch $0.operation {
            case .identify, .membership: true
            default: false
            }
        }
        if loginSent {
            pending.insert(Pending(.refresh), at: 0)
            loginSent = false
        }
        pending.append(Pending(operation))
    }

    mutating func revoke() {
        owner = nil
        ownerKind = .anonymous
        permission = nil
        registration = nil
        endpoint = nil
        loginSent = false
        revoked = true
        pending = [Pending(.revoke)]
    }

    mutating func resolveOwnershipConflict() throws {
        let failed = pending.removeFirst()
        loginSent = false
        discardMemberships()
        switch failed.operation {
        case .logout: pending.insert(Pending(.logout), at: 0)
        case .claim(let token, _):
            if lastRegistrationChange == nil { pending.append(Pending(.register(token))) }
        case .identify, .membership, .invalidateRegistration: break
        default: throw PushboyError.invalidResponse
        }
        pending.insert(Pending(.refresh), at: 0)
    }

    private mutating func discardMemberships() {
        pending.removeAll {
            if case .membership = $0.operation { return true }
            return false
        }
    }

    mutating func resolveRegistrationConflict(_ current: Registration?, for request: Request) throws -> Operation? {
        guard let expected = request.expectedRegistrationVersion else { throw PushboyError.invalidResponse }
        pending.removeFirst()
        if current == registration {
            guard case .claim = request.operation else { throw PushboyError.invalidResponse }
        } else {
            guard let current else { throw PushboyError.invalidResponse }
            try adoptRegistration(current, expectedVersion: expected)
        }
        guard lastRegistrationChange == nil else { return nil }
        if case .claim(let token, _) = request.operation, (current?.registrationVersion ?? 0) == expected {
            pending.append(Pending(.register(token)))
            return .register(token)
        }
        let retry: Operation
        if request.operation == .invalidateRegistration {
            guard current?.valid == true, current?.id == request.expectedRegistrationId else { return nil }
            retry = .invalidateRegistration
        } else if let requested = request.operation.endpoint, current?.valid != true || requested != endpoint {
            retry = .register(requested)
        } else { return nil }
        pending.insert(Pending(retry), at: 0)
        return retry
    }

    private mutating func adoptRegistration(_ current: Registration, expectedVersion: Int64) throws {
        let sameID = current.id == registration?.id
        let invalidated = sameID && registration?.valid == true && !current.valid
        guard !current.id.isZero, current.provider == "apns", !current.providerConfigId.isZero,
              !sameID || current.providerConfigId == registration?.providerConfigId,
              current.registrationVersion > expectedVersion || (current.registrationVersion == expectedVersion && invalidated)
        else { throw PushboyError.invalidResponse }
        if !sameID { endpoint = nil }
        registration = current
    }

    func nextRequest(publicAppKey: String) -> Request? {
        guard let next = pending.first else { return nil }
        let isPush = next.operation.changesRegistration
        return Request(
            publicAppKey: publicAppKey, installationId: id, operationId: next.id,
            operation: next.operation, owner: owner,
            expectedRegistrationId: isPush ? registration?.id : nil,
            expectedRegistrationVersion: isPush ? registration?.registrationVersion ?? 0 : nil
        )
    }

    mutating func apply(_ response: Response, to request: Request) throws {
        pending.removeFirst()
        loginSent = false
        switch (request.operation, response) {
        case (_, .revoked):
            revoke()
            pending = []
        case (.revoke, .accepted), (.membership, .accepted):
            break
        case (.invalidateRegistration, .accepted):
            guard let current = registration else { throw PushboyError.invalidResponse }
            registration = Registration(
                id: current.id, providerConfigId: current.providerConfigId, provider: current.provider,
                registrationVersion: current.registrationVersion, valid: false
            )
        case (.register(let token), .bound(let source)):
            guard !source.registrationId.isZero, source.registrationId != registration?.id,
                  source.registrationVersion > 0, source.ownershipVersion > 0 else {
                throw PushboyError.invalidResponse
            }
            if lastRegistrationChange == nil {
                pending.insert(Pending(.claim(token, source)), at: 0)
            }
        case (.register(let token), .registration(let result)), (.claim(let token, _), .registration(let result)):
            guard !result.id.isZero, result.provider == "apns", result.providerConfigId == token.providerConfigId,
                  result.registrationVersion > 0, result.registrationVersion - 1 == request.expectedRegistrationVersion,
                  endpoint == nil || (endpoint == token) == (registration?.id == result.id) else {
                throw PushboyError.invalidResponse
            }
            registration = result
            endpoint = token
        case (_, .installation(let result)):
            guard result.id == id, !result.uid.isZero, result.ownershipVersion > 0 else {
                throw PushboyError.invalidResponse
            }
            try applyOwner(result, to: request.operation)
        default:
            throw PushboyError.invalidResponse
        }
    }

    private mutating func applyOwner(_ result: Installation, to operation: Operation) throws {
        let advanced = result.ownershipVersion - 1 == owner?.ownershipVersion
        switch operation {
        case .enroll:
            guard owner == nil else { throw PushboyError.invalidResponse }
        case .refresh, .permission:
            guard let owner, result == owner || result.ownershipVersion > owner.ownershipVersion else {
                throw PushboyError.invalidResponse
            }
            if result != owner {
                ownerKind = .unknown
                discardMemberships()
            }
            if case .permission(let value) = operation { permission = value }
        case .identify:
            let repeated = ownerKind != .anonymous && result == owner
            guard advanced || repeated else { throw PushboyError.invalidResponse }
            ownerKind = .identified
        case .logout:
            let sameUID = owner?.uid == result.uid
            guard advanced, ownerKind == .unknown || sameUID == (ownerKind == .anonymous) else {
                throw PushboyError.invalidResponse
            }
            ownerKind = .anonymous
        default:
            throw PushboyError.invalidResponse
        }
        owner = result
    }
}
