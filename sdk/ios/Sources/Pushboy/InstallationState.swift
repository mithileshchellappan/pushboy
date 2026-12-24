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
    case failed(PushboyError)
}

enum Revocation: String, Codable {
    case byHost, byServer
}

struct InstallationState: Codable, Equatable {
    let id: UUID
    var owner: Installation?
    var revocation: Revocation?
    var pending = [Pending(.enroll)]

    init(id: UUID = UUID()) {
        self.id = id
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
            Request(publicAppKey: publicAppKey, installationId: id, operationId: $0.id, operation: $0.operation)
        }
    }

    mutating func apply(_ response: Response, to request: Request) throws -> Outcome {
        let operation = request.operation
        if case .rejected = response { return .failed(.rejected(operation)) }
        pending.removeAll { $0.id == request.operationId }

        switch (operation, response) {
        case (.revoke, .accepted), (.revoke, .revoked):
            return .settled
        case (_, .revoked):
            retire(.byServer, pending: [])
            return .settled
        case (.enroll, .installation(let result)) where result.id == id:
            owner = result
            return .settled
        default:
            throw PushboyError.invalidResponse
        }
    }
}
