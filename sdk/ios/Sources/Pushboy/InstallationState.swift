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

struct InstallationState: Codable, Equatable {
    let id: UUID
    var owner: Installation?
    var revoked = false
    var pending = [Pending(.enroll)]

    init(id: UUID = UUID()) {
        self.id = id
    }

    mutating func revoke() {
        retire(pending: [Pending(.revoke)])
    }

    private mutating func retire(pending remaining: [Pending] = []) {
        self = InstallationState(id: id)
        revoked = true
        pending = remaining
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
        case (_, .revoked):
            retire()
            return operation == .revoke ? .settled : .failed(.revoked)
        case (.revoke, .accepted):
            return .settled
        case (.enroll, .installation(let result)) where result.id == id:
            owner = result
            return .settled
        default:
            throw PushboyError.invalidResponse
        }
    }
}
