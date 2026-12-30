import Foundation
import Pushboy
import Testing

@Test func enrollmentWhoseReplyWasLostIsRepeated() async throws {
    let recording = try Recording("enrollment")
    let client = try recording.client()
    await #expect(throws: Failure.offline) { try await client.sync() }
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.owner?.id == client.installationId)
}

@Test func installationRetiredByTheServerIsReportedAndReplaced() async throws {
    let recording = try Recording("retired")
    let client = try recording.client()
    let original = client.installationId
    await #expect(throws: Failure.offline) { try await client.sync() }
    await #expect(throws: PushboyError.revoked) { try await client.sync() }
    #expect(client.isRevoked)
    #expect(client.pendingCount == 0)
    try client.startNewInstallation()
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(!client.isRevoked)
    #expect(client.installationId != original)
}

private actor Recording {
    private let sandbox = Sandbox()
    private var exchanges: [[String: Any]]
    private var ids: [String: String] = [:]

    init(_ name: String) throws {
        let file = try #require(Bundle.module.url(
            forResource: name, withExtension: "json", subdirectory: "Fixtures/exchanges"
        ))
        let recorded = try JSONSerialization.jsonObject(with: Data(contentsOf: file))
        exchanges = try #require(recorded as? [[String: Any]]).filter { $0["sender"] == nil }
    }

    var isFinished: Bool { exchanges.isEmpty }

    nonisolated func client() throws -> PushboyClient {
        try sandbox.client { request in try await self.respond(to: request) }
    }

    private func respond(to request: Request) throws -> Response {
        let (status, reply) = try send(request.http())
        switch status {
        case 200, 201: return try .installation(decode(Installation.self, reply))
        case 410: return .revoked
        default: return .rejected
        }
    }

    private func send(_ sent: Request.HTTP) throws -> (status: Int, reply: Any?) {
        let recorded = try #require(exchanges.first, "\(sent.method) \(sent.path) was not recorded")
        exchanges.removeFirst()
        let path = try #require(recorded["path"] as? String)
        match(recorded["method"], sent.method)
        match(path.segments, sent.path.segments)
        match(recorded["body"], sent.body)
        if recorded["lost"] != nil { throw Failure.offline }
        return try (#require(recorded["status"] as? Int), recorded["reply"].map(fill))
    }

    private func match(_ recorded: Any?, _ sent: Any?) {
        switch (recorded, sent) {
        case let (recorded as [String: Any], sent as [String: Any]):
            #expect(Set(recorded.keys) == Set(sent.keys))
            for (name, value) in recorded { match(value, sent[name]) }
        case let (recorded as [String], sent as [String]):
            #expect(recorded.count == sent.count)
            for (value, sent) in zip(recorded, sent) { match(value, sent) }
        case let (name as String, id as String) where name.hasPrefix("$"):
            if ids[name] == nil, !ids.values.contains(id) { ids[name] = id }
            #expect(ids[name] == id, "\(name)")
        default:
            #expect(recorded as? NSObject == sent as? NSObject)
        }
    }

    private func fill(_ recorded: Any) -> Any {
        if let fields = recorded as? [String: Any] { return fields.mapValues(fill) }
        guard let name = recorded as? String, name.hasPrefix("$") else { return recorded }
        let id = ids[name] ?? UUID().text
        ids[name] = id
        return id
    }

    private func decode<Value: Decodable>(_ type: Value.Type, _ reply: Any?) throws -> Value {
        try JSONDecoder().decode(type, from: JSONSerialization.data(withJSONObject: #require(reply)))
    }
}

private extension Request {
    typealias HTTP = (method: String, path: String, body: [String: Any]?)

    func http() throws -> HTTP {
        switch operation {
        case .enroll: return ("PUT", "/v1/devices/\(installationId.text)", [:])
        case .revoke: throw Failure.unexpected
        }
    }
}

private extension String {
    var segments: [String] { components(separatedBy: "/") }
}

private extension UUID {
    var text: String { uuidString.lowercased() }
}
