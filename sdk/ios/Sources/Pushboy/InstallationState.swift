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

    private var requestedOwner: InstallationOperation? {
        pending.last { $0.operation.changesOwner }?.operation
    }

    mutating func changeOwner(_ operation: InstallationOperation) {
        guard requestedOwner != operation else { return }
        let isLoginSent = pending.contains { $0.id == sentLogin }
        if let login = pending.firstIndex(where: \.operation.isIdentify) {
            pending[login...].removeAll { $0.operation.isIdentify || $0.operation.topic != nil }
        }
        if ownership?.isIdentify == true, operation != ownership { discardMembershipsOfCurrentOwner() }
        if isLoginSent { abandonLogin() }
        if requestedOwner != operation { pending.append(Pending(operation)) }
    }

    mutating func setMembership(_ topic: Topic, subscribed: Bool) {
        let operation = InstallationOperation.membership(topic, subscribed: subscribed)
        let latest = pending.last { $0.operation.topic == topic || $0.operation.changesOwner }
        if latest?.operation != operation { pending.append(Pending(operation)) }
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

    func nextRequest(publicAppKey: String) -> Request? {
        pending.first.map {
            Request(
                publicAppKey: publicAppKey, installationId: id, operationId: $0.id,
                operation: $0.operation, owner: owner
            )
        }
    }

    mutating func willSend(_ request: Request) {
        if request.operation.isIdentify { sentLogin = request.operationId }
    }

    mutating func apply(_ response: Response, to request: Request) throws -> Outcome {
        let operation = request.operation
        if case .rejected = response, operation.mustComplete { throw PushboyError.rejected(operation) }
        pending.removeAll { $0.id == request.operationId }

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
        case (_, .installation(let result)):
            try adoptOwner(result, after: operation)
            return .settled
        case (.identify, .ownershipConflict), (.membership, .ownershipConflict):
            discardMembershipsOfCurrentOwner()
            refreshOwner()
            return .failed(.ownershipConflict)
        case (.logout, .ownershipConflict):
            pending.insert(Pending(.logout), at: 0)
            refreshOwner()
            return .retrying(.ownershipConflict)
        default:
            throw PushboyError.invalidResponse
        }
    }

    private mutating func adoptOwner(_ result: Installation, after operation: InstallationOperation) throws {
        guard result.id == id else { throw PushboyError.invalidResponse }
        let previous = owner
        let isNext = result.ownershipVersion - 1 == previous?.ownershipVersion
        owner = result
        switch operation {
        case .identify where isNext || ownership != .logout && result == previous:
            ownership = operation
        case .logout where isNext && (ownership?.isIdentify != true || result.uid != previous?.uid):
            ownership = operation
        case .enroll, .refresh:
            break
        default:
            throw PushboyError.invalidResponse
        }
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

    private mutating func discardMembershipsOfCurrentOwner() {
        let end = pending.firstIndex(where: \.operation.changesOwner) ?? pending.endIndex
        pending[..<end].removeAll { $0.operation.topic != nil }
    }
}

extension InstallationOperation {
    var isIdentify: Bool {
        if case .identify = self { true } else { false }
    }

    var changesOwner: Bool { isIdentify || self == .logout }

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
