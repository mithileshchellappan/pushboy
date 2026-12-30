import Foundation
import Pushboy
import Testing

private let token = Data([0, 0xab, 0xff])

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

@Test func reinstalledAppClaimsItsToken() async throws {
    let recording = try Recording("reinstall")
    do {
        let client = try recording.client()
        try client.identify(namespace: "store", externalId: "customer")
        try client.didRegisterForRemoteNotifications(deviceToken: token)
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    let client = try recording.client()
    try await client.sync()
    try client.logout()
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.valid == true)
}

@Test func rotatedTokenReplacesTheLastOneAndIsConfirmedOncePerLaunch() async throws {
    let recording = try Recording("rotation")
    do {
        let client = try recording.client()
        try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    do {
        let client = try recording.client()
        try client.updateNotificationPermission(.denied)
        try client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
        try await client.sync()
        try client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
        #expect(client.pendingCount == 0)
    }
    let client = try recording.client()
    try client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
    try client.updateNotificationPermission(.denied)
    try client.invalidateRegistration()
    try client.invalidateRegistration()
    try await client.sync()
    #expect(client.registration?.valid == false)
    try client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.registrationVersion == 4)
}

@Test func tokenRejectedBeforeItsReplyArrivedIsRegisteredAgain() async throws {
    let recording = try Recording("rejected-token")
    do {
        let client = try recording.client()
        try client.didRegisterForRemoteNotifications(deviceToken: token)
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    let client = try recording.client()
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.valid == true)
}

@Test func claimFollowsASourceThatChanged() async throws {
    let recording = try Recording("stale-claim")
    let client = try recording.client()
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.valid == true)
}

@Test func turningPushOffAlsoReleasesThePreviousInstallation() async throws {
    let recording = try Recording("push-off")
    let client = try recording.client()
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try client.invalidateRegistration()
    await #expect(throws: Failure.offline) { try await client.sync() }
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.valid == false)
}

@Test func tokenClaimedElsewhereIsClaimedBackAtTheNextLaunch() async throws {
    let recording = try Recording("claimed-elsewhere")
    do {
        let client = try recording.client()
        try client.didRegisterForRemoteNotifications(deviceToken: token)
        try await client.sync()
    }
    let client = try recording.client()
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.valid == true)
}

@Test func invalidationFollowsARegistrationThatChanged() async throws {
    let recording = try Recording("stale-invalidation")
    let client = try recording.client()
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    try client.invalidateRegistration()
    await #expect(throws: Failure.offline) { try await client.sync() }
    #expect(client.registration?.valid == true)
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.valid == false)
}

@Test func loginOvertakenByTheBackendIsReportedAndNotRepeated() async throws {
    let recording = try Recording("stale-login")
    let client = try recording.client()
    try await client.sync()
    try client.identify(namespace: "store", externalId: "customer")
    await #expect(throws: PushboyError.ownershipConflict) { try await client.sync() }
    #expect(client.owner == nil)
    try client.identify(namespace: "store", externalId: "customer")
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.isIdentified)
}

@Test func repeatedLoginIsCheckedBeforeAConflictIsReported() async throws {
    let recording = try Recording("repeated-login")
    let client = try recording.client()
    try client.identify(namespace: "store", externalId: "customer")
    try await client.sync()
    try client.identify(namespace: "store", externalId: "customer")
    await #expect(throws: Failure.offline) { try await client.sync() }
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.isIdentified)
}

@Test(arguments: [true, false])
func loginWhoseReplyWasLostIsUndone(backendRefusesTheRetry: Bool) async throws {
    let recording = try Recording("lost-login")
    do {
        let client = try recording.client()
        try client.identify(namespace: "store", externalId: "customer")
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    let client = try recording.client(proof: backendRefusesTheRetry ? nil : "mock-proof")
    if backendRefusesTheRetry {
        let login = InstallationOperation.identify(namespace: "store", externalId: "customer")
        await #expect(throws: PushboyError.rejected(login)) { try await client.sync() }
    } else {
        try client.logout()
        #expect(client.owner == nil)
        try await client.sync()
    }
    #expect(await recording.isFinished)
    #expect(client.owner?.ownershipVersion == 3)
    #expect(!client.isIdentified)
}

@Test func lateLoginCannotTakeOverTheAccountTheHostReturnedTo() async throws {
    let recording = try Recording("late-login")
    let client = try recording.client()
    try client.identify(namespace: "store", externalId: "customer")
    try await client.sync()
    try client.identify(namespace: "store", externalId: "other")
    await #expect(throws: Failure.offline) { try await client.sync() }
    try client.identify(namespace: "store", externalId: "customer")
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.isIdentified)
}

@Test func logoutFollowsAnAccountAssignedByTheBackend() async throws {
    let recording = try Recording("stale-logout")
    let client = try recording.client()
    try await client.sync()
    try client.logout()
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.owner?.ownershipVersion == 3)
}

@Test func accountAssignedBeforeEnrollmentCanIdentifyAndLogOut() async throws {
    let recording = try Recording("assigned-account")
    let client = try recording.client()
    try client.identify(namespace: "store", externalId: "customer")
    try await client.sync()
    #expect(client.isIdentified)
    for _ in 1...2 {
        try client.logout()
        #expect(client.owner == nil)
        try await client.sync()
        #expect(!client.isIdentified)
    }
    #expect(await recording.isFinished)
}

@Test func deletedAccountRetiresTheInstallationAndFreesItsToken() async throws {
    let recording = try Recording("deleted-account")
    let client = try recording.client()
    try client.identify(namespace: "store", externalId: "customer")
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    try client.logout()
    await #expect(throws: PushboyError.revoked) { try await client.sync() }
    #expect(client.registration == nil)
    try client.startNewInstallation()
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    #expect(await recording.isFinished)
    #expect(client.registration?.valid == true)
}

@Test func missingTopicIsReportedAndSkipped() async throws {
    let recording = try Recording("topics")
    let client = try recording.client()
    let missing = InstallationOperation.membership(.publicTopic("missing"), subscribed: true)
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    try client.setSubscription(.publicTopic("missing"), subscribed: true)
    try client.setSubscription(.publicTopic("news"), subscribed: false)
    await #expect(throws: PushboyError.rejected(missing)) { try await client.sync() }
    try await client.sync()
    #expect(await recording.isFinished)
}

actor Recording {
    private let sandbox = Sandbox()
    private var exchanges: [[String: Any]]
    private(set) var ids = ["$route": route.text]

    init(_ name: String) throws {
        let file = try #require(Bundle.module.url(
            forResource: name, withExtension: "json", subdirectory: "Fixtures/exchanges"
        ))
        let recorded = try JSONSerialization.jsonObject(with: Data(contentsOf: file))
        exchanges = try #require(recorded as? [[String: Any]]).filter { $0["sender"] == nil }
    }

    var isFinished: Bool { exchanges.isEmpty }
    var next: [String: Any]? { exchanges.first }

    nonisolated func client(proof: String? = "mock-proof") throws -> PushboyClient {
        try sandbox.client(proof: { _ in proof }) { request, _ in try await self.respond(to: request) }
    }

    private func respond(to request: Request) throws -> Response {
        let (status, reply) = try send(request.http())
        switch (request.operation, status) {
        case (_, 204): return .accepted
        case (_, 410): return .revoked
        case (.identify, 409), (.logout, 409): return .ownershipConflict
        case (.register, 409) where reply != nil:
            return try .bound(#require(decode([String: ClaimSource].self, reply)["source"]))
        case (.register, 409), (.claim, 409), (.invalidateRegistration, 404), (.invalidateRegistration, 409):
            let (status, current) = try send(("GET", request.registrationPath, nil))
            return try .registrationConflict(current: status == 404 ? nil : decode(Registration.self, current))
        case (.register, 200), (.claim, 200): return try .registration(decode(Registration.self, reply))
        case (_, 200), (_, 201): return try .installation(decode(Installation.self, reply))
        default: return .rejected
        }
    }

    func send(_ sent: Request.HTTP) throws -> (status: Int, reply: Any?) {
        let recorded = try #require(exchanges.first, "\(sent.method) \(sent.path) was not recorded")
        exchanges.removeFirst()
        let path = try #require(recorded["path"] as? String)
        match(recorded["method"], sent.method)
        match(path.segments, sent.path.segments)
        match(recorded["body"], sent.body)
        if recorded["lost"] != nil || recorded["delayed"] != nil { throw Failure.offline }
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
        case let (name as String, sent as String) where name.hasPrefix("$"):
            let id = sent.lowercased()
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

extension Request {
    typealias HTTP = (method: String, path: String, body: [String: Any]?)

    var registrationPath: String { "/v1/devices/\(installationId.text)/push-registration" }

    func http() throws -> HTTP {
        let installation = "/v1/devices/\(installationId.text)"
        let user = "/v1/users/\(owner?.uid.text ?? "")"
        var body: [String: Any] = ["operationId": operationId.text]
        body["expectedOwnershipVersion"] = expectedOwnershipVersion
        body["expectedRegistrationId"] = expectedRegistrationId?.text
        body["expectedRegistrationVersion"] = expectedRegistrationVersion
        switch operation {
        case .enroll, .refresh:
            #expect(expectedOwnershipVersion == nil)
            return ("PUT", installation, [:])
        case .permission(let permission):
            return ("PUT", installation, ["notificationPermission": permission.rawValue])
        case .identify(let namespace, let externalId):
            body["identity"] = ["namespace": namespace, "externalId": externalId]
            return ("POST", installation + "/identify", body)
        case .logout:
            return ("POST", installation + "/logout", body)
        case .register(let endpoint):
            body["providerConfigId"] = endpoint.providerConfigId.text
            body["token"] = endpoint.token
            return ("PUT", registrationPath, body)
        case .claim(let endpoint, let source):
            body["providerConfigId"] = endpoint.providerConfigId.text
            body["token"] = endpoint.token
            body["source"] = [
                "registrationId": source.registrationId.text,
                "registrationVersion": source.registrationVersion,
                "ownershipVersion": source.ownershipVersion
            ]
            return ("POST", registrationPath + "/claim", body)
        case .invalidateRegistration:
            let versions = "ownershipVersion=\(expectedOwnershipVersion ?? 0)&registrationVersion=\(expectedRegistrationVersion ?? 0)"
            return ("DELETE", "\(user)/tokens/\(expectedRegistrationId?.text ?? "")?\(versions)", nil)
        case .membership(let topic, let subscribed):
            let name = switch topic {
            case .publicTopic(let name), .privateTopic(let name): name
            }
            return (subscribed ? "PUT" : "DELETE", "\(user)/topics/\(name)", nil)
        case .revoke:
            throw Failure.unexpected
        }
    }
}

private extension String {
    var segments: [String] { components(separatedBy: CharacterSet(charactersIn: "/?&=")) }
}

private extension UUID {
    var text: String { uuidString.lowercased() }
}
