import Foundation
import Pushboy

struct Backend {
    private struct Device {
        var owner = UUID()
        var version: Int64 = 1
        var latest: UUID?
        var permission: NotificationPermission?
        var isLegacy = false
        var isRetired = false
    }

    private struct Endpoint {
        var id = UUID()
        var token: String
        var version: Int64 = 1
        var latest: UUID?
        var isValid = true
    }

    private struct Change: Equatable {
        let operation: InstallationOperation
        let ownershipVersion: Int64?
        let registrationId: UUID?
        let registrationVersion: Int64?

        init(_ request: Request) {
            operation = request.operation
            ownershipVersion = request.expectedOwnershipVersion
            registrationId = request.expectedRegistrationId
            registrationVersion = request.expectedRegistrationVersion
        }
    }

    private var devices: [UUID: Device] = [:]
    private var endpoints: [UUID: Endpoint] = [:]
    private var subscriptions: Set<[String]> = []
    private var accounts: [String: UUID] = [:]
    private var applied: [UUID: Change] = [:]

    func installation(_ id: UUID) -> Installation? {
        devices[id].map { Installation(id: id, uid: $0.owner, ownershipVersion: $0.version) }
    }

    func isRetired(_ id: UUID) -> Bool {
        devices[id]?.isRetired == true
    }

    func account(of id: UUID) -> String? {
        accounts.first { $0.value == devices[id]?.owner }?.key
    }

    func permission(of id: UUID) -> NotificationPermission? {
        devices[id]?.permission
    }

    func activeToken(of id: UUID) -> String? {
        endpoints[id].flatMap { $0.isValid ? $0.token : nil }
    }

    func isHeld(_ token: String, otherThan id: UUID) -> Bool {
        holder(of: token, otherThan: id) != nil
    }

    func canClaim(_ token: String, for id: UUID) -> Bool {
        guard let holder = holder(of: token, otherThan: id), let device = devices[holder] else { return true }
        return !device.isLegacy || device.owner == devices[id]?.owner
    }

    func hasApplied(_ request: Request) -> Bool {
        applied[request.operationId] != nil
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
        case .enroll, .refresh:
            return .installation(installation(id)!)
        case .permission(let permission):
            devices[id]?.permission = permission
            return .installation(installation(id)!)
        case .identify(_, let customer):
            return changeOwner(request, to: customer)
        case .logout:
            return changeOwner(request, to: nil)
        case .register(let endpoint):
            return register(request, endpoint.token)
        case .claim(let endpoint, let source):
            return isCurrentOwner ? register(request, endpoint.token, from: source) : registrationConflict(id)
        case .invalidateRegistration:
            guard isCurrentOwner, endpoints[id]?.isValid == true, endpoints[id]?.id == request.expectedRegistrationId,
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

    private func holder(of token: String, otherThan id: UUID) -> UUID? {
        endpoints.first { $0.key != id && $0.value.isValid && $0.value.token == token }?.key
    }

    private mutating func changeOwner(_ request: Request, to customer: String?) -> Response {
        let id = request.installationId
        if let previous = applied[request.operationId] {
            let isReplay = previous == Change(request) && devices[id]?.latest == request.operationId
            return isReplay ? .installation(installation(id)!) : .ownershipConflict
        }
        guard devices[id]?.version == request.expectedOwnershipVersion else { return .ownershipConflict }
        assignOwner(of: id, to: customer)
        devices[id]?.latest = request.operationId
        applied[request.operationId] = Change(request)
        return .installation(installation(id)!)
    }

    private mutating func register(_ request: Request, _ token: String, from source: ClaimSource? = nil) -> Response {
        let id = request.installationId
        let current = endpoints[id]
        if let previous = applied[request.operationId] {
            let isReplay = previous == Change(request) && current?.latest == request.operationId
            return isReplay ? .registration(registration(id)!) : registrationConflict(id)
        }
        guard current?.id == request.expectedRegistrationId,
              current?.version ?? 0 == request.expectedRegistrationVersion,
              canClaim(token, for: id) else { return registrationConflict(id) }
        let holder = holder(of: token, otherThan: id)
        let held = holder.map { holder in
            ClaimSource(
                registrationId: endpoints[holder]!.id, registrationVersion: endpoints[holder]!.version,
                ownershipVersion: devices[holder]!.version
            )
        }
        guard source == held else { return source == nil ? .bound(held!) : registrationConflict(id) }
        if let holder { release(holder) }
        endpoints[id] = Endpoint(
            id: current?.token == token ? current!.id : UUID(), token: token,
            version: (current?.version ?? 0) + 1, latest: request.operationId
        )
        applied[request.operationId] = Change(request)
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

    mutating func holdElsewhere(_ token: String) {
        hold(token, by: Device())
    }

    mutating func holdLegacy(_ token: String, for customer: String) {
        let owner = accounts[customer] ?? UUID()
        accounts[customer] = owner
        hold(token, by: Device(owner: owner, isLegacy: true))
    }

    private mutating func hold(_ token: String, by device: Device) {
        guard !endpoints.values.contains(where: { $0.isValid && $0.token == token }) else { return }
        let id = UUID()
        devices[id] = device
        endpoints[id] = Endpoint(token: token)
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
        for other in others(than: id) { endpoints[other]?.version += 1 }
    }

    mutating func changeOtherOwners(than id: UUID) {
        for other in others(than: id) { devices[other]?.version += 1 }
    }

    mutating func releaseOthers(than id: UUID) {
        for other in endpoints.keys where other != id { rejectToken(of: other) }
    }

    private func others(than id: UUID) -> [UUID] {
        endpoints.keys.filter { $0 != id && endpoints[$0]!.isValid && !devices[$0]!.isLegacy }
    }
}
