import Foundation
import Pushboy
import Testing

@Test func offlineRestartReplaysEnrollmentThenLoginWithFreshProof() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    do {
        let client = try sandbox.client(proof: { _ in "unused" }) { request, _ in
            await history.record(request)
            throw Failure.offline
        }
        try client.identify(namespace: "shop", externalId: "customer")
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    do {
        let client = try sandbox.client(proof: { _ in "first-proof" }) { request, proof in
            if request.operation == .enroll {
                #expect(await history.requests == [request])
                return request.installed()
            }
            #expect(proof == "first-proof")
            #expect(request.expectedOwnershipVersion == 1)
            await history.record(request)
            throw Failure.offline
        }
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    #expect(try !String(contentsOf: sandbox.stateFile(), encoding: .utf8).contains("first-proof"))
    let client = try sandbox.client(proof: { _ in "second-proof" }) { request, proof in
        #expect(await history.requests.last == request)
        #expect(proof == "second-proof")
        return request.installed(account, version: 2)
    }
    try await client.sync()
    #expect(client.owner?.uid == account)
    #expect(client.pendingCount == 0)
}

@Test func logoutSupersedesSuspendedProof() async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in
        await gate.pause()
        return "late-proof"
    }) { request, proof in
        #expect(proof == nil)
        await history.record(request)
        return request.installed(version: request.operation == .enroll ? 1 : 2)
    }
    try client.identify(namespace: "shop", externalId: "customer")
    let sync = Task { try await client.sync() }
    await gate.waitUntilPaused()
    try client.logout()
    await gate.release()
    try await sync.value
    #expect(await history.operations == [.enroll, .logout])
    #expect(client.owner?.ownershipVersion == 2)
    #expect(!client.isIdentified)
}

@Test func logoutCompletesInOneSyncWhenTheLostLoginLandsLate() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        let hasLanded = await history.operations.contains(.logout)
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: throw Failure.offline
        case .refresh: return hasLanded ? request.installed(account, version: 2) : request.installed()
        case .logout where request.expectedOwnershipVersion == 1: return .ownershipConflict
        case .logout: return request.installed(UUID(), version: 3)
        default: throw Failure.unexpected
        }
    }
    try client.identify(namespace: "shop", externalId: "alice")
    await #expect(throws: Failure.offline) { try await client.sync() }
    try client.logout()
    try await client.sync()
    #expect(await Array(history.operations.dropFirst(2)) == [.refresh, .logout, .refresh, .logout])
    #expect(client.owner?.ownershipVersion == 3)
    #expect(!client.isIdentified)
}

@Test func overtakenLoginCannotRestoreAnAccountOrApplyItsTopics() async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify:
            await gate.pause()
            return request.installed(account, version: 2)
        case .refresh: return request.installed(account, version: 2)
        case .logout:
            #expect(request.expectedOwnershipVersion == 2)
            return request.installed(UUID(), version: 3)
        default: throw Failure.unexpected
        }
    }
    try client.identify(namespace: "shop", externalId: "alice")
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    let sync = Task { try await client.sync() }
    await gate.waitUntilPaused()
    try client.logout()
    #expect(client.owner == nil)
    await gate.release()
    try await sync.value
    #expect(!client.isIdentified)
    #expect(client.owner?.ownershipVersion == 3)
}

private struct InvalidReply: Sendable, CustomTestStringConvertible {
    typealias Change = @Sendable (PushboyClient) throws -> Void
    typealias Reply = @Sendable (Request) -> Response

    let testDescription: String
    let change: Change
    let reply: Reply

    init(_ description: String, _ change: @escaping Change, _ reply: @escaping Reply) {
        testDescription = description
        self.change = change
        self.reply = reply
    }

    static let registrationId = UUID()
    static let reportPermission: Change = { try $0.updateNotificationPermission(.denied) }
    static let logOut: Change = { try $0.logout() }
    static let logIn: Change = { try $0.identify(namespace: "shop", externalId: "bob") }
    static let rotate: Change = { try $0.didRegisterForRemoteNotifications(deviceToken: Data([2])) }
    static let confirm: Change = { try $0.didRegisterForRemoteNotifications(deviceToken: Data([1])) }

    static func registration(
        _ id: UUID = UUID(), route: UUID = route, provider: String = "apns", version: Int64 = 2
    ) -> Response {
        .registration(Registration(
            id: id, providerConfigId: route, provider: provider, registrationVersion: version, valid: true
        ))
    }

    static let all = [
        InvalidReply("another installation", reportPermission) { _ in
            .installation(Installation(id: UUID(), uid: account, ownershipVersion: 2))
        },
        InvalidReply("no owner", reportPermission) { $0.installed(UUID(uuidString: "00000000-0000-0000-0000-000000000000")!, version: 2) },
        InvalidReply("no owner version", reportPermission) { $0.installed(account, version: 0) },
        InvalidReply("no installation", reportPermission) { _ in .accepted },
        InvalidReply("login that stays logged out", { try logOut($0); try logIn($0) }) { $0.installed(version: 3) },
        InvalidReply("login that skips a version", logIn) { $0.installed(UUID(), version: 4) },
        InvalidReply("logout that keeps the account", logOut) { $0.installed(account, version: 3) },
        InvalidReply("logout that skips a version", logOut) { $0.installed(version: 4) },
        InvalidReply("token on another route", rotate) { _ in registration(route: UUID()) },
        InvalidReply("token for another provider", rotate) { _ in registration(provider: "fcm") },
        InvalidReply("token that skips a version", rotate) { _ in registration(version: 3) },
        InvalidReply("new token with the old ID", rotate) { _ in registration(registrationId) },
        InvalidReply("old token with a new ID", confirm) { _ in registration() },
        InvalidReply("token held by itself", rotate) { _ in
            .bound(ClaimSource(registrationId: registrationId, registrationVersion: 1, ownershipVersion: 2))
        },
        InvalidReply("token held without versions", rotate) { _ in
            .bound(ClaimSource(registrationId: UUID(), registrationVersion: 0, ownershipVersion: 0))
        },
        InvalidReply("conflict without a version", rotate) { _ in .registrationConflict(registrationId, version: 0, valid: true) }
    ]
}

@Test(arguments: InvalidReply.all)
private func invalidReplyLeavesTheRequestPending(_ invalid: InvalidReply) async throws {
    let sandbox = Sandbox()
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
            switch request.operation {
            case .enroll: return request.installed()
            case .identify: return request.installed(account, version: 2)
            case .register: return request.registered(InvalidReply.registrationId)
            default: throw Failure.unexpected
            }
        }
        try client.identify(namespace: "shop", externalId: "alice")
        try InvalidReply.confirm(client)
        try await client.sync()
    }
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        if case .claim = request.operation { throw Failure.unexpected }
        await history.record(request)
        return invalid.reply(request)
    }
    let registration = client.registration
    try invalid.change(client)
    for _ in 1...2 {
        await #expect(throws: PushboyError.invalidResponse) { try await client.sync() }
        #expect(client.pendingCount == 1)
    }
    let attempts = await history.requests.suffix(2)
    #expect(attempts.first == attempts.last)
    #expect(client.registration == registration)
    #expect(client.notificationPermission == nil)
}

@Test func rejectedAndUnprovenChangesAreReportedWithoutBlockingPush() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { request in
        if case .membership = request.operation { return nil }
        return "mock-proof"
    }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify(_, "blocked"), .membership: return .rejected
        case .identify: return request.installed(account, version: 2)
        case .register(let endpoint): return endpoint.token == "ff" ? .rejected : request.registered()
        default: throw Failure.unexpected
        }
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([255]))
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    try client.setSubscription(.publicTopic("deleted"), subscribed: true)
    try client.identify(namespace: "shop", externalId: "blocked")
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    var rejected: [InstallationOperation] = []
    func syncCollectingRejections() async throws {
        while client.pendingCount > 0 {
            do { try await client.sync() } catch PushboyError.rejected(let operation) { rejected.append(operation) }
        }
    }
    try await syncCollectingRejections()
    #expect(!client.isIdentified)
    try client.identify(namespace: "shop", externalId: "alice")
    try await client.sync()
    try client.setSubscription(.privateTopic("orders"), subscribed: true)
    try await syncCollectingRejections()
    try #require(rejected.count == 4)
    #expect(rejected[0] == .membership(.publicTopic("deleted"), subscribed: true))
    #expect(rejected[1] == .identify(namespace: "shop", externalId: "blocked"))
    #expect(rejected[3] == .membership(.privateTopic("orders"), subscribed: true))
    guard case .register(let endpoint) = rejected[2] else { throw Failure.unexpected }
    #expect(endpoint.token == "ff")
    #expect(!"\(PushboyError.rejected(rejected[2]))".contains("ff"))
    #expect(client.isIdentified)
    #expect(client.registration?.valid == true)
}

@Test func rejectedEnrollmentAndLogoutStayPending() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        let attempts = await history.requests.count
        if attempts.isMultiple(of: 2) { return request.installed(version: Int64(attempts / 2)) }
        return .rejected
    }
    await #expect(throws: PushboyError.rejected(.enroll)) { try await client.sync() }
    try client.logout()
    await #expect(throws: PushboyError.rejected(.logout)) { try await client.sync() }
    try await client.sync()
    let requests = await history.requests
    #expect(requests.map(\.operation) == [.enroll, .enroll, .logout, .logout])
    #expect(requests[2] == requests[3])
}

@Test func accountChangesGoAheadOfAFailingRegistration() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        let next = (request.expectedOwnershipVersion ?? 0) + 1
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: next)
        case .logout: return request.installed(UUID(), version: next)
        case .membership: return .accepted
        default: throw Failure.offline
        }
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    try client.updateNotificationPermission(.denied)
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    try client.identify(namespace: "shop", externalId: "alice")
    await #expect(throws: Failure.offline) { try await client.sync() }
    #expect(client.owner?.uid == account)
    try client.logout()
    await #expect(throws: Failure.offline) { try await client.sync() }
    #expect(client.owner?.ownershipVersion == 3)
    #expect(!client.isIdentified)
    #expect(client.pendingCount == 2)
}

@Test func repeatedOfflineLaunchesDoNotGrowTheQueue() async throws {
    let sandbox = Sandbox()
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
            if request.operation == .enroll { return request.installed() }
            throw Failure.offline
        }
        try client.identify(namespace: "shop", externalId: "alice")
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    for _ in 1...3 {
        let client = try sandbox.client(proof: { _ in "mock-proof" }) { _, _ in throw Failure.unexpected }
        try client.identify(namespace: "shop", externalId: "bob")
        try client.logout()
        try client.logout()
        try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        try client.updateNotificationPermission(.authorized)
        try client.setSubscription(.publicTopic("news"), subscribed: true)
        #expect(client.pendingCount == 5)
    }
}
