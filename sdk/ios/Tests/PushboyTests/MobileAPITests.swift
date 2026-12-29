#if os(iOS) || os(macOS)
import Foundation
@testable import Pushboy
import Testing

private let token = Data([0, 0xab, 0xff])

@Test func phoneRepeatsLostRequestsWithTheSameSecretAfterARestart() async throws {
    let conversation = try Conversation("registration")
    let app = Sandbox()
    do {
        let client = try conversation.launch(app)
        try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        await #expect(throws: URLError.self) { try await client.sync() }
        await #expect(throws: URLError.self) { try await client.sync() }
    }
    let client = try conversation.launch(app)
    try await client.sync()
    try client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
    try await client.sync()
    #expect(await conversation.isFinished)
    #expect(client.owner?.id == client.installationId)
    #expect(client.registration?.registrationVersion == 2)
}

@Test func reinstalledPhoneTakesItsTokenOverWithTheSecretOfTheInstallationThatHoldsIt() async throws {
    let conversation = try Conversation("reinstalled-twice")
    let firstApp = Sandbox(), secondApp = Sandbox(), app = Sandbox()
    let first = try conversation.launch(firstApp)
    try first.didRegisterForRemoteNotifications(deviceToken: token)
    try await first.sync()
    try await conversation.launch(secondApp).sync()
    let client = try conversation.launch(app)
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    await #expect(throws: URLError.self) { try await client.sync() }
    try await client.sync()
    #expect(await conversation.isFinished)
    #expect(client.registration?.valid == true)
}

@Test func phoneAsksForTheCurrentRegistrationWhenItsClaimIsOutOfDate() async throws {
    let conversation = try Conversation("changed-holder")
    let firstApp = Sandbox(), app = Sandbox()
    let first = try conversation.launch(firstApp)
    try first.didRegisterForRemoteNotifications(deviceToken: token)
    try await first.sync()
    let client = try conversation.launch(app)
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    #expect(await conversation.isFinished)
    #expect(client.registration?.valid == true)
}

@Test func phoneWithoutTheHoldersSecretReportsThatItCannotTakeTheTokenOver() async throws {
    let conversation = try Conversation("unknown-holder")
    let app = Sandbox()
    do {
        let client = try conversation.launch(app)
        try client.didRegisterForRemoteNotifications(deviceToken: token)
        try await client.sync()
    }
    let client = try conversation.launch(app)
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    let error = await #expect(throws: PushboyError.self) { try await client.sync() }
    guard case .rejected(.claim) = error else { throw try #require(error) }
    #expect(await conversation.isFinished)
    #expect(client.pendingCount == 0)
    #expect(client.registration?.valid == false)
}

@Test func suspendedPhoneWaitsAndRevokedPhoneStartsOver() async throws {
    let conversation = try Conversation("revoked")
    let app = Sandbox()
    do {
        let client = try conversation.launch(app)
        try client.didRegisterForRemoteNotifications(deviceToken: token)
        await #expect(throws: PushboyError.unavailable) { try await client.sync() }
        #expect(client.pendingCount == 1)
        try await client.sync()
    }
    let client = try conversation.launch(app)
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    await #expect(throws: PushboyError.revoked) { try await client.sync() }
    try client.startNewInstallation()
    try await client.sync()
    #expect(await conversation.isFinished)
}

@Test(arguments: [
    (200, "<html>", PushboyError.invalidResponse), (200, "{}", .invalidResponse), (401, "", .invalidResponse),
    (403, "<html>", .invalidResponse), (404, "404 page not found", .invalidResponse), (410, "", .invalidResponse),
    (400, #"{"code": "unknown"}"#, .invalidResponse), (409, #"{"code": "token_held"}"#, .invalidResponse),
    (429, "Slow down", .unavailable), (500, "", .unavailable), (502, "<html>", .unavailable)
])
func answerThatIsNotFromPushboyKeepsTheChange(status: Int, body: String, error: PushboyError) async throws {
    let app = Sandbox()
    let client = try app.phone(of: FakeServer.start { _ in (status, Data(body.utf8)) })
    await #expect(throws: error) { try await client.sync() }
    #expect(client.pendingCount == 1)
}

@Test func redirectIsNotFollowedWithTheSecret() async throws {
    let app = Sandbox(), calls = Log<URLRequest>()
    let other = FakeServer.start { call in
        calls.add(call)
        return (200, Data())
    }
    let client = try app.phone(of: FakeServer.start { _ in (307, Data(other.absoluteString.utf8)) })
    await #expect(throws: PushboyError.invalidResponse) { try await client.sync() }
    #expect(calls.all.isEmpty)
}

@Test(arguments: [
    ("retry", PushboyError.unavailable), ("installation_gone", .revoked), ("registration_conflict", .invalidResponse)
])
func answerToTheQuestionAfterAConflictCanBeARefusal(code: String, error: PushboyError) async throws {
    let app = Sandbox()
    let client = try app.phone(of: FakeServer.start { call in
        guard call.url?.lastPathComponent == "push-registration" else { return try (201, call.enrolled()) }
        return (409, Data(#"{"code": "\#(call.httpMethod == "GET" ? code : "registration_conflict")"}"#.utf8))
    })
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    await #expect(throws: error) { try await client.sync() }
}

@Test func requestIsStoppedWhenItsTimeIsUp() async throws {
    let app = Sandbox(), stopped = Log<Bool>()
    let server = FakeServer.start { _ in
        defer { stopped.add(Task.isCancelled) }
        try await Task.sleep(nanoseconds: 5_000_000_000)
        return (200, Data())
    }
    let client = try app.phone(of: server, sleep: { _ in try await Task.sleep(nanoseconds: 1_000_000) })
    await #expect(throws: PushboyError.timedOut) { try await client.sync() }
    try await eventually { stopped.all == [true] }
}

@Test func onlyTheNewestSecretsAreTriedForATokenThatIsHeldElsewhere() async throws {
    let app = Sandbox(), credentials = SavedCredentials(), claims = Log<String?>()
    for number in 1...12 { credentials.add("secret \(number)", for: UUID()) }
    let client = try app.phone(of: FakeServer.start { call in
        switch call.url?.lastPathComponent {
        case "push-registration":
            let source = #"{"registrationId": "\#(UUID())", "registrationVersion": 1, "ownershipVersion": 1}"#
            return (409, Data(#"{"code": "token_held", "source": \#(source)}"#.utf8))
        case "claim":
            claims.add(call.value(forHTTPHeaderField: "X-Pushboy-Source-Credential"))
            return (403, Data(#"{"code": "rejected"}"#.utf8))
        default: return try (201, call.enrolled())
        }
    }, credentials)
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    await #expect(throws: PushboyError.self) { try await client.sync() }
    #expect(claims.all == (3...12).reversed().map { "secret \($0)" })
    #expect(client.pendingCount == 0)
}

@Test func unknownProviderRouteIsReportedAndDropped() async throws {
    let app = Sandbox()
    let client = try app.phone(of: FakeServer.start { call in
        guard call.url?.lastPathComponent == "push-registration" else { return try (201, call.enrolled()) }
        return (404, Data(#"{"code": "provider_not_found"}"#.utf8))
    })
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    let register = InstallationOperation.register(APNsEndpoint(providerConfigId: route, token: "00abff"))
    await #expect(throws: PushboyError.rejected(register)) { try await client.sync() }
    #expect(client.pendingCount == 0)
}

@Test func changeWithoutAPhoneRouteIsRefusedBeforeItIsSaved() throws {
    let app = Sandbox(), client = try app.phoneWithRealKeychain()
    let changes: [() throws -> Void] = [
        client.logout, client.invalidateRegistration, client.revoke,
        { try client.updateNotificationPermission(.authorized) },
        { try client.setSubscription(.publicTopic("news"), subscribed: true) }
    ]
    for change in changes { #expect(throws: PushboyError.unsupported) { try change() } }
    #expect(throws: PushboyError.proofRequired) { try client.identify(namespace: "store", externalId: "customer") }
    #expect(client.pendingCount == 1)
}

@Test func changesSavedForAMockAreDroppedUnlessAPhoneCanSendThem() async throws {
    let app = Sandbox()
    do {
        let client = try app.client { _, _ in throw Failure.offline }
        try client.updateNotificationPermission(.authorized)
        try client.didRegisterForRemoteNotifications(deviceToken: token)
        try client.setSubscription(.publicTopic("news"), subscribed: true)
        #expect(client.pendingCount == 4)
    }
    let client = try app.phone(of: FakeServer.start { call in
        guard call.url?.lastPathComponent == "push-registration" else { return try (201, call.enrolled()) }
        return (404, Data(#"{"code": "provider_not_found"}"#.utf8))
    })
    #expect(client.pendingCount == 2)
    let register = InstallationOperation.register(APNsEndpoint(providerConfigId: route, token: "00abff"))
    await #expect(throws: PushboyError.rejected(register)) { try await client.sync() }
    #expect(client.pendingCount == 0)
}

@Test func accountThatWasLoggedOutWithAMockDoesNotReturn() async throws {
    let app = Sandbox()
    do {
        let client = try app.client(proof: { _ in "mock-proof" }) { request, _ in
            request.operation.isIdentify ? request.installed(account, version: 2) : request.installed()
        }
        try client.identify(namespace: "store", externalId: "customer")
        try await client.sync()
        #expect(client.isIdentified)
        try client.logout()
    }
    let client = try app.phone(of: FakeServer.start { _ in throw Failure.offline })
    #expect(!client.isIdentified)
    #expect(client.owner == nil)
}

@Test func installationWithoutItsSecretIsReplaced() async throws {
    let app = Sandbox(), calls = Log<URLRequest>()
    let original = try await {
        let client = try app.client { request, _ in request.installed() }
        try await client.sync()
        return client.installationId
    }()
    let client = try app.phone(of: FakeServer.start { call in
        calls.add(call)
        return try (201, call.enrolled())
    })
    #expect(client.installationId == original)
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    await #expect(throws: PushboyError.revoked) { try await client.sync() }
    #expect(calls.all.isEmpty)
    try client.startNewInstallation()
    try await client.sync()
    #expect(calls.all.count == 1)
}

@Test func enrolledPhoneKeepsItsInstallationWhileTheKeychainCannotBeRead() async throws {
    let app = Sandbox()
    try await app.phone(of: FakeServer.start { call in try (201, call.enrolled()) }).sync()
    let client = try app.phone(of: FakeServer.start { _ in throw Failure.unexpected }, LockedCredentials())
    try client.didRegisterForRemoteNotifications(deviceToken: token)
    await #expect(throws: Failure.offline) { try await client.sync() }
    #expect(!client.isRevoked)
    #expect(client.pendingCount == 1)
    #if os(iOS)
    #expect(throws: NSError.self) { try Keychain(service: "pushboy").read() }
    #endif
}

@Test func nothingIsSentWhileTheKeychainRefusesTheSecret() async throws {
    let app = Sandbox(), client = try app.phoneWithRealKeychain()
    let error = await #expect(throws: NSError.self) { try await client.sync() }
    #expect(error?.domain == NSOSStatusErrorDomain)
    #expect(error?.code == Int(errSecMissingEntitlement))
    #expect(client.pendingCount == 1)
}

@Test(arguments: [
    ("https://push.example.com", true), ("HTTPS://push.example.com/pushboy", true), ("http://localhost:8080", true),
    ("http://127.0.0.1:8080", true), ("http://[::1]:8080", true), ("http://push.example.com", false),
    ("ftp://localhost", false), ("push.example.com", false), ("https:", false)
])
func addressNeedsHTTPSUnlessItIsThisDevice(address: String, isAllowed: Bool) throws {
    let app = Sandbox(), url = try #require(URL(string: address))
    func open() throws { _ = try PushboyClient(publicAppKey: "app", providerConfigId: route, apiURL: url, storageDirectory: app.directory) }
    if isAllowed { try open() } else { #expect(throws: PushboyError.invalidInput) { try open() } }
}

private struct LockedCredentials: CredentialStore {
    func read() throws -> [Credential] { throw Failure.offline }
    func add(_ secret: String, for installationId: UUID) throws { throw Failure.unexpected }
}

private extension Sandbox {
    func phoneWithRealKeychain() throws -> PushboyClient {
        try PushboyClient(
            publicAppKey: "app", providerConfigId: route, apiURL: #require(URL(string: "http://localhost:1")),
            storageDirectory: directory
        )
    }
}

private struct Conversation {
    private let recording: Recording
    private let server: URL
    private let credentials = SavedCredentials()

    init(_ name: String) throws {
        let recording = try Recording("phone/" + name)
        self.recording = recording
        server = FakeServer.start { [credentials] call in
            let secrets = credentials.read().map { ($0.installationId.uuidString.lowercased(), $0.secret) }
            return try await recording.respond(to: call, Dictionary(uniqueKeysWithValues: secrets))
        }
    }

    var isFinished: Bool { get async { await recording.isFinished } }

    func launch(_ app: Sandbox) throws -> PushboyClient {
        try app.phone(of: server, credentials)
    }
}

private extension Recording {
    func respond(to call: URLRequest, _ secrets: [String: String]) throws -> (status: Int, body: Data) {
        let previous = next?["previous"] as? String
        let path = try #require(call.url?.path)
        #expect(path.hasPrefix("/push/v1/mobile/devices/"))
        let body = try call.httpBody.map { try #require(JSONSerialization.jsonObject(with: $0) as? [String: Any]) }
        let answer: (status: Int, reply: Any?)?
        do {
            answer = try send((call.httpMethod ?? "", String(path.dropFirst("/push".count)), body))
        } catch Failure.offline {
            answer = nil
        }

        let secret = try #require(secrets[path.components(separatedBy: "/")[5].lowercased()])
        #expect(secret.range(of: "^[A-Za-z0-9_-]{43}$", options: .regularExpression) != nil)
        #expect(Set(secrets.values).count == secrets.count)
        #expect(call.value(forHTTPHeaderField: "Authorization") == "Bearer \(secret)")
        #expect(call.value(forHTTPHeaderField: "X-Pushboy-App-Key") == "app")
        #expect(call.value(forHTTPHeaderField: "X-Pushboy-Source-Credential") == previous.flatMap { ids[$0] }.flatMap { secrets[$0] })
        #expect(call.value(forHTTPHeaderField: "Content-Type") == (body == nil ? nil : "application/json"))

        guard let answer else { throw URLError(.networkConnectionLost) }
        return try (answer.status, JSONSerialization.data(withJSONObject: #require(answer.reply)))
    }
}

private extension URLRequest {
    func enrolled() throws -> Data {
        let id = try #require(url?.lastPathComponent)
        return Data(#"{"id": "\#(id)", "uid": "\#(anonymous)", "ownershipVersion": 1, "kind": "anonymous"}"#.utf8)
    }
}
#endif
