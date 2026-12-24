import Foundation
import Pushboy

struct Backend {
    private struct Device {
        var owner = UUID()
        var version: Int64 = 1
        var latest: UUID?
        var isRetired = false
    }

    private struct Change: Equatable {
        let operation: InstallationOperation
        let ownershipVersion: Int64?

        init(_ request: Request) {
            operation = request.operation
            ownershipVersion = request.expectedOwnershipVersion
        }
    }

    private var devices: [UUID: Device] = [:]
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
        case .identify(_, let customer):
            return changeOwner(request, to: customer)
        case .logout:
            return changeOwner(request, to: nil)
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

    private mutating func retire(_ id: UUID) {
        devices[id]?.isRetired = true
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
}
