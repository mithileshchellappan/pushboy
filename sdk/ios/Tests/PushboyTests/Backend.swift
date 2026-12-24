import Foundation
import Pushboy

struct Backend {
    private struct Device {
        var owner = UUID()
        var version: Int64 = 1
        var latest: UUID?
        var isRetired = false
    }

    private struct Endpoint {
        var id = UUID()
        var token: String
        var version: Int64 = 1
        var latest: UUID?
        var isValid = true
    }

    private var devices: [UUID: Device] = [:]
    private var endpoints: [UUID: Endpoint] = [:]
    private var subscriptions: Set<[String]> = []
    private var accounts: [String: UUID] = [:]
    private var reservedTokens: [String: String] = [:]
    private var applied: [UUID: Request] = [:]

    func isRetired(_ id: UUID) -> Bool {
        devices[id]?.isRetired == true
    }

    func canClaim(_ token: String, for id: UUID) -> Bool {
        reservedTokens[token].map { $0 == account(of: id) } ?? true
    }

    func account(of id: UUID) -> String? {
        accounts.first { $0.value == devices[id]?.owner }?.key
    }

    func activeToken(of id: UUID) -> String? {
        endpoints[id].flatMap { $0.isValid ? $0.token : nil }
    }

    func isSubscribed(_ id: UUID, to topic: String) -> Bool {
        devices[id].map { subscriptions.contains([$0.owner.uuidString, topic]) } ?? false
    }

    mutating func respond(to request: Request) -> Response {
        let id = request.installationId
        let device = devices[id] ?? Device()
        if device.isRetired { return .revoked }
        devices[id] = device
        let isCurrentOwner = request.expectedOwnershipVersion == device.version
        switch request.operation {
        case .enroll, .refresh, .permission:
            return installation(id)
        case .identify(_, let customer):
            return changeOwner(request, to: customer)
        case .logout:
            return changeOwner(request, to: nil)
        case .register(let endpoint):
            return register(request, endpoint.token)
        case .claim(let endpoint, let source):
            return isCurrentOwner ? register(request, endpoint.token, from: source) : .ownershipConflict
        case .invalidateRegistration:
            guard isCurrentOwner else { return .ownershipConflict }
            guard endpoints[id]?.isValid == true, endpoints[id]?.id == request.expectedRegistrationId,
                  endpoints[id]?.version == request.expectedRegistrationVersion else { return registrationConflict(id) }
            rejectToken(of: id)
            return .accepted
        case .membership(.publicTopic("missing"), _):
            return isCurrentOwner ? .rejected : .ownershipConflict
        case .membership(.publicTopic(let topic), let subscribed), .membership(.privateTopic(let topic), let subscribed):
            guard isCurrentOwner else { return .ownershipConflict }
            let subscription = [device.owner.uuidString, topic]
            if subscribed { subscriptions.insert(subscription) } else { subscriptions.remove(subscription) }
            return .accepted
        case .revoke:
            retire(id)
            return .accepted
        }
    }

    private func installation(_ id: UUID) -> Response {
        let device = devices[id]!
        return .installation(Installation(id: id, uid: device.owner, ownershipVersion: device.version))
    }

    private func registration(_ id: UUID) -> Registration? {
        endpoints[id].map {
            Registration(
                id: $0.id, providerConfigId: route, provider: "apns", registrationVersion: $0.version, valid: $0.isValid
            )
        }
    }

    private func registrationConflict(_ id: UUID) -> Response {
        .registrationConflict(current: registration(id))
    }

    private mutating func changeOwner(_ request: Request, to customer: String?) -> Response {
        let id = request.installationId
        if let previous = applied[request.operationId] {
            return previous == request && devices[id]?.latest == request.operationId ? installation(id) : .ownershipConflict
        }
        guard devices[id]?.version == request.expectedOwnershipVersion else { return .ownershipConflict }
        assignOwner(of: id, to: customer)
        devices[id]?.latest = request.operationId
        applied[request.operationId] = request
        return installation(id)
    }

    private mutating func register(_ request: Request, _ token: String, from source: ClaimSource? = nil) -> Response {
        let id = request.installationId
        let current = endpoints[id]
        if let previous = applied[request.operationId] {
            let isReplay = previous == request && current?.latest == request.operationId
            return isReplay ? .registration(registration(id)!) : registrationConflict(id)
        }
        guard current?.id == request.expectedRegistrationId,
              current?.version ?? 0 == request.expectedRegistrationVersion else { return registrationConflict(id) }
        if let customer = reservedTokens[token] {
            guard account(of: id) == customer else { return registrationConflict(id) }
            holdElsewhere(token, owner: devices[id]!.owner)
        }
        let holder = endpoints.first { $0.key != id && $0.value.isValid && $0.value.token == token }
        let held = holder.map { holder in
            ClaimSource(
                registrationId: holder.value.id, registrationVersion: holder.value.version,
                ownershipVersion: devices[holder.key]!.version
            )
        }
        guard source == held else { return source == nil ? .bound(held!) : registrationConflict(id) }
        if let holder { release(holder.key) }
        endpoints[id] = Endpoint(
            id: current?.token == token ? current!.id : UUID(), token: token,
            version: (current?.version ?? 0) + 1, latest: request.operationId
        )
        applied[request.operationId] = request
        return .registration(registration(id)!)
    }

    private mutating func release(_ id: UUID) {
        endpoints[id]?.isValid = false
        endpoints[id]?.version += 1
        endpoints[id]?.latest = nil
    }

    private mutating func retire(_ id: UUID) {
        devices[id]?.isRetired = true
        endpoints[id] = nil
    }

    mutating func assignOwner(of id: UUID, to customer: String?) {
        guard let device = devices[id], !device.isRetired else { return }
        let isAnonymous = account(of: id) == nil
        let owner = customer.flatMap { accounts[$0] } ?? (isAnonymous ? device.owner : UUID())
        if let customer { accounts[customer] = owner }
        devices[id]?.owner = owner
        devices[id]?.latest = nil
        if isAnonymous || owner != device.owner { devices[id]?.version += 1 }
    }

    mutating func deleteAccount(of id: UUID) {
        guard let customer = account(of: id), let owner = accounts.removeValue(forKey: customer) else { return }
        for id in devices.keys where devices[id]?.owner == owner { retire(id) }
    }

    mutating func holdElsewhere(_ token: String, owner: UUID = UUID()) {
        reservedTokens[token] = nil
        guard !endpoints.values.contains(where: { $0.isValid && $0.token == token }) else { return }
        let id = UUID()
        devices[id] = Device(owner: owner)
        endpoints[id] = Endpoint(token: token)
    }

    mutating func reserve(_ token: String, for customer: String) {
        guard !endpoints.values.contains(where: { $0.isValid && $0.token == token }) else { return }
        accounts[customer] = accounts[customer] ?? UUID()
        reservedTokens[token] = customer
    }

    mutating func rejectToken(of id: UUID) {
        endpoints[id]?.isValid = false
    }

    mutating func claimElsewhere(from id: UUID) {
        guard let token = activeToken(of: id) else { return }
        release(id)
        holdElsewhere(token)
    }

    mutating func reconfirmOthers(than id: UUID) {
        for other in endpoints.keys where other != id && endpoints[other]!.isValid { endpoints[other]?.version += 1 }
    }

    mutating func changeOtherOwners(than id: UUID) {
        for other in endpoints.keys where other != id && endpoints[other]!.isValid { devices[other]?.version += 1 }
    }
}
