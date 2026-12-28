import Foundation
import Pushboy

struct Exchanges {
    private var recorded: [[String: Any]]

    init(topics: [String]) {
        recorded = topics.map {
            ["method": "POST", "path": "/v1/topics", "body": ["id": $0, "name": $0], "status": 201, "reply": ["ID": $0]]
        }
    }

    mutating func add(_ request: Request, _ response: Response, isNew: Bool, owner: Installation?) throws {
        let sent = try request.http()
        let refresh: Request.HTTP = ("PUT", "/v1/devices/\(request.installationId)", [:])
        switch (request.operation, response) {
        case (_, .installation(let installation)): try add(sent, isNew ? 201 : 200, installation)
        case (_, .registration(let registration)): try add(sent, 200, registration)
        case (_, .bound(let source)): try add(sent, 409, ["source": source])
        case (let operation, .registrationConflict(let current)):
            let isFound = current?.valid == true && current?.id == request.expectedRegistrationId && owner?.uid == request.owner?.uid
            try add(sent, operation != .invalidateRegistration || isFound ? 409 : 404)
            try add(("GET", request.registrationPath, nil), current == nil ? 404 : 200, current)
        case (.invalidateRegistration, .revoked):
            try add(sent, 404)
            try add(refresh, 410)
        case (.membership, .ownershipConflict): try add(refresh, 200, owner)
        case (.membership, .revoked): try add(refresh, 410)
        case (_, .ownershipConflict): try add(sent, 409)
        case (_, .accepted): try add(sent, 204)
        case (_, .rejected): try add(sent, 404)
        case (_, .revoked): try add(sent, 410)
        }
    }

    mutating func addDeletion(of uid: UUID) throws {
        try add(("DELETE", "/v1/users/\(uid)", nil), 204)
    }

    func write(to file: URL) throws {
        let text = try String(decoding: JSONSerialization.data(withJSONObject: recorded), as: UTF8.self)
        try text.replacingOccurrences(of: route.uuidString, with: "$route", options: .caseInsensitive)
            .write(to: file, atomically: true, encoding: .utf8)
    }

    private mutating func add(_ sent: Request.HTTP, _ status: Int, _ reply: (any Encodable)? = nil) throws {
        var exchange: [String: Any] = ["method": sent.method, "path": sent.path, "status": status]
        exchange["body"] = sent.body
        exchange["reply"] = try reply.map { try JSONSerialization.jsonObject(with: JSONEncoder().encode($0)) }
        recorded.append(exchange)
    }
}
