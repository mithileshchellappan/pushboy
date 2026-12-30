import Foundation
@testable import Pushboy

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
    private(set) var exchanges: Exchanges?

    init(exchanges: Exchanges? = nil) {
        self.exchanges = exchanges
    }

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

    func key(of id: UUID, _ operations: [UUID], _ number: (UUID?) -> Int64) -> [Int64] {
        let holders = [id] + others(than: id).sorted { endpoints[$0]!.token < endpoints[$1]!.token }
        return holders.flatMap { id -> [Int64] in
            guard let device = devices[id] else { return [] }
            let owner = [number(device.owner), device.version, number(device.latest)]
            guard let endpoint = endpoints[id] else { return owner }
            return owner + [
                number(endpoint.id), Int64(endpoint.token)!, endpoint.version, number(endpoint.latest), endpoint.isValid ? 1 : 0
            ]
        } + [number(accounts["alice"]), number(accounts["bob"])] + operations.flatMap { id -> [Int64] in
            guard let change = applied[id] else { return [-1] }
            return [change.ownershipVersion ?? -1, number(change.registrationId), change.registrationVersion ?? -1]
        }
    }

    mutating func respond(to request: Request) -> Response {
        let isNew = devices[request.installationId] == nil
        let response = answer(request)
        let owner = installation(request.installationId)
        try! exchanges?.add(request, response, isNew: isNew, owner: owner)
        return response
    }

    private mutating func answer(_ request: Request) -> Response {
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
            endpoints[id]?.isValid = false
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
        guard let device = devices[id], device.version == request.expectedOwnershipVersion else { return .ownershipConflict }
        let isAnonymous = account(of: id) == nil
        let owner = customer.flatMap { accounts[$0] } ?? (isAnonymous ? device.owner : UUID())
        if let customer { accounts[customer] = owner }
        devices[id]?.owner = owner
        devices[id]?.latest = request.operationId
        if isAnonymous || owner != device.owner { devices[id]?.version += 1 }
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
        if let holder {
            endpoints[holder]?.isValid = false
            endpoints[holder]?.version += 1
            endpoints[holder]?.latest = nil
        }
        endpoints[id] = Endpoint(
            id: current?.token == token ? current!.id : UUID(), token: token,
            version: (current?.version ?? 0) + 1, latest: request.operationId
        )
        applied[request.operationId] = Change(request)
        return .registration(registration(id)!)
    }

    private mutating func retire(_ id: UUID) {
        devices[id]?.isRetired = true
        endpoints[id] = nil
    }

    mutating func assignOwner(of id: UUID, to customer: String?) {
        guard devices[id]?.isRetired == false else { return }
        send(customer.map { .identify(namespace: "store", externalId: $0) } ?? .logout, for: id)
    }

    mutating func deleteAccount(of id: UUID) {
        guard let customer = account(of: id), let owner = accounts.removeValue(forKey: customer) else { return }
        for id in devices.keys where devices[id]?.owner == owner { retire(id) }
        try! exchanges?.addDeletion(of: owner)
    }

    mutating func holdElsewhere(_ token: String) {
        if isFree(token) { takeOver(token) }
    }

    mutating func holdLegacy(_ token: String, for customer: String) {
        guard exchanges == nil, isFree(token) else { return }
        let id = UUID(), owner = accounts[customer] ?? UUID()
        accounts[customer] = owner
        devices[id] = Device(owner: owner, isLegacy: true)
        endpoints[id] = Endpoint(token: token)
    }

    private func isFree(_ token: String) -> Bool {
        !endpoints.values.contains { $0.isValid && $0.token == token }
    }

    mutating func rejectToken(of id: UUID) {
        if activeToken(of: id) != nil { send(.invalidateRegistration, for: id) }
    }

    mutating func claimElsewhere(from id: UUID) {
        if let token = activeToken(of: id) { takeOver(token) }
    }

    mutating func reconfirmOthers(than id: UUID) {
        for other in others(than: id) {
            send(.register(APNsEndpoint(providerConfigId: route, token: endpoints[other]!.token)), for: other)
        }
    }

    mutating func changeOtherOwners(than id: UUID) {
        for other in others(than: id) { send(.logout, for: other) }
    }

    mutating func releaseOthers(than id: UUID) {
        for other in endpoints.keys where other != id { rejectToken(of: other) }
    }

    private func others(than id: UUID) -> [UUID] {
        endpoints.keys.filter { $0 != id && endpoints[$0]!.isValid && !devices[$0]!.isLegacy }
    }

    private mutating func takeOver(_ token: String) {
        let id = UUID(), endpoint = APNsEndpoint(providerConfigId: route, token: token)
        send(.enroll, for: id)
        if case .bound(let source) = send(.register(endpoint), for: id) { send(.claim(endpoint, source), for: id) }
    }

    @discardableResult
    private mutating func send(_ operation: InstallationOperation, for id: UUID) -> Response {
        let isPush = operation.changesRegistration
        return respond(to: Request(
            publicAppKey: "app", installationId: id, operationId: UUID(), operation: operation, owner: installation(id),
            expectedRegistrationId: isPush ? endpoints[id]?.id : nil,
            expectedRegistrationVersion: isPush ? endpoints[id]?.version ?? 0 : nil
        ))
    }
}
