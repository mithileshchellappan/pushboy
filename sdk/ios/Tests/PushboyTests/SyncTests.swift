import Foundation
import Pushboy
import Testing

@Test func offlineRestartRetriesTheSameEnrollment() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    do {
        let client = try sandbox.client { request, _ in
            await history.record(request)
            throw Failure.offline
        }
        await #expect(throws: Failure.offline) { try await client.sync() }
        #expect(client.owner == nil)
    }
    let client = try sandbox.client { request, _ in
        await history.record(request)
        return request.installed()
    }
    try await client.sync()
    try await client.sync()
    let requests = await history.requests
    #expect(requests.count == 2)
    #expect(requests.first == requests.last)
    #expect(requests.first?.installationId == client.installationId)
    #expect(client.owner?.uid == anonymous)
    #expect(client.pendingCount == 0)
}

@Test func concurrentSyncsSendOneEnrollment() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        try await Task.sleep(nanoseconds: 20_000_000)
        return request.installed()
    }
    try await withThrowingTaskGroup(of: Void.self) { group in
        for _ in 1...20 {
            group.addTask {
                try await client.sync()
                #expect(client.pendingCount == 0)
            }
        }
        try await group.waitForAll()
    }
    #expect(await history.requests.count == 1)
}

@Test func overlappingSyncsAllReportAFailure() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { _, _ in
        try await Task.sleep(nanoseconds: 20_000_000)
        throw Failure.offline
    }
    await withTaskGroup(of: Void.self) { group in
        for _ in 1...20 {
            group.addTask { await #expect(throws: Failure.offline) { try await client.sync() } }
        }
    }
}

@Test func repliesThatDoNotFitLeaveTheRequestPending() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        switch await history.requests.count {
        case 1: return .accepted
        case 2: return .installation(Installation(id: UUID(), uid: anonymous, ownershipVersion: 1))
        default: return request.installed()
        }
    }
    for _ in 1...2 {
        await #expect(throws: PushboyError.invalidResponse) { try await client.sync() }
        #expect(client.owner == nil)
    }
    try await client.sync()
    #expect(client.owner?.uid == anonymous)
    try client.revoke()
    await #expect(throws: PushboyError.invalidResponse) { try await client.sync() }
    #expect(client.pendingCount == 1)
    #expect(await Set(history.requests.map(\.operationId)).count == 2)
}

@Test func requestsThatMustCompleteStayPendingWhenRefused() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        guard await history.requests.filter({ $0 == request }).count == 2 else { return .rejected }
        switch request.operation {
        case .enroll: return request.installed()
        case .logout where request.expectedOwnershipVersion == 1: return .ownershipConflict
        case .refresh: return request.installed(version: 2)
        case .logout: return request.installed(version: 3)
        case .revoke: return .accepted
        default: throw Failure.unexpected
        }
    }
    try client.logout()
    #expect(try await syncCollectingRefusals(client) == [.enroll, .logout, .refresh, .logout])
    try client.revoke()
    #expect(try await syncCollectingRefusals(client) == [.revoke])
    #expect(await history.requests.count == 10)
}

@Test func refusedChangesAreReportedWithoutBlockingPush() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { request in
        if case .membership = request.operation { return nil }
        return "mock-proof"
    }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: 2)
        case .membership: return .rejected
        case .register(let endpoint): return endpoint.token == "ff" ? .rejected : request.registered()
        default: throw Failure.unexpected
        }
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([255]))
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    try client.setSubscription(.publicTopic("deleted"), subscribed: true)
    try client.identify(namespace: "shop", externalId: "alice")
    var refused = try await syncCollectingRefusals(client)
    try client.setSubscription(.privateTopic("orders"), subscribed: true)
    refused += try await syncCollectingRefusals(client)
    try #require(refused.count == 3)
    #expect(refused[0] == .membership(.publicTopic("deleted"), subscribed: true))
    guard case .register(let endpoint) = refused[1] else { throw Failure.unexpected }
    #expect(endpoint.token == "ff")
    #expect(!"\(PushboyError.rejected(refused[1]))".contains("ff"))
    #expect(refused[2] == .membership(.privateTopic("orders"), subscribed: true))
    #expect(client.isIdentified)
    #expect(client.registration?.valid == true)
}

@Test func refusedTopicDoesNotHoldBackALogout() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { request, _ in
        switch request.operation {
        case .enroll: return request.installed(account)
        case .membership: return .rejected
        case .logout: return request.installed(version: 2)
        default: throw Failure.unexpected
        }
    }
    try client.setSubscription(.publicTopic("deleted"), subscribed: true)
    try client.logout()
    let deleted = InstallationOperation.membership(.publicTopic("deleted"), subscribed: true)
    await #expect(throws: PushboyError.rejected(deleted)) { try await client.sync() }
    #expect(client.owner?.ownershipVersion == 2)
}

private func syncCollectingRefusals(_ client: PushboyClient) async throws -> [InstallationOperation] {
    var refused: [InstallationOperation] = []
    while client.pendingCount > 0, refused.count < 10 {
        do { try await client.sync() } catch PushboyError.rejected(let operation) { refused.append(operation) }
    }
    return refused
}

@Test(arguments: [true, false])
func revocationReplacesAnEnrollmentInFlight(enrollmentSucceeds: Bool) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        guard request.operation == .enroll else { return .accepted }
        await gate.pause()
        guard enrollmentSucceeds else { throw Failure.offline }
        return request.installed()
    }
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.revoke()
    await gate.release()
    try await sync.value
    #expect(await history.operations == [.enroll, .revoke])
    #expect(client.isRevoked)
    #expect(client.owner == nil)
}

@Test func revokedInstallationStaysRevokedUntilAnotherIsStarted() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let original: UUID
    do {
        let client = try sandbox.client { request, _ in
            if request.operation == .enroll { return request.installed() }
            await history.record(request)
            throw Failure.offline
        }
        original = client.installationId
        try await client.sync()
        #expect(throws: PushboyError.installationInUse) { try client.startNewInstallation() }
        try client.revoke()
        #expect(client.owner == nil)
        await #expect(throws: Failure.offline) { try await client.sync() }
        #expect(throws: PushboyError.installationInUse) { try client.startNewInstallation() }
    }
    let client = try sandbox.client { request, _ in
        if request.operation == .enroll { return request.installed() }
        #expect(await history.requests == [request])
        return .revoked
    }
    #expect(client.installationId == original)
    #expect(client.isRevoked)
    try client.revoke()
    #expect(client.pendingCount == 1)
    try await client.sync()
    #expect(throws: PushboyError.revoked) { try client.logout() }
    try client.startNewInstallation()
    try await client.sync()
    #expect(client.installationId != original)
    #expect(client.owner?.uid == anonymous)
}

@Test func revocationByTheServerIsReportedUntilTheAppResponds() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let transport: Transport = { request, _ in
        await history.record(request)
        return .revoked
    }
    for _ in 1...2 {
        let client = try sandbox.client(transport: transport)
        await #expect(throws: PushboyError.revoked) { try await client.sync() }
        #expect(client.isRevoked)
    }
    let client = try sandbox.client(transport: transport)
    try client.revoke()
    try await client.sync()
    #expect(client.isRevoked)
    #expect(await history.requests.count == 1)
}

@Test func revocationLearnedFromATopicIsReported() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { request, _ in request.operation == .enroll ? request.installed() : .revoked }
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    await #expect(throws: PushboyError.revoked) { try await client.sync() }
    #expect(client.isRevoked)
}

@Test func everyAppAndPhoneHasItsOwnInstallation() async throws {
    let phone = Sandbox()
    let otherPhone = Sandbox()
    func client(_ sandbox: Sandbox, _ key: String) throws -> PushboyClient {
        try sandbox.client(key: key) { request, _ in
            #expect(request.publicAppKey == key)
            return request.operation == .enroll ? request.installed() : .accepted
        }
    }
    let revoked = try client(phone, "shop")
    let others = try [client(phone, "Shop"), client(otherPhone, "shop")]
    #expect(Set(([revoked] + others).map(\.installationId)).count == 3)
    for client in [revoked] + others { try await client.sync() }
    try revoked.revoke()
    try await revoked.sync()
    #expect(others.allSatisfy { !$0.isRevoked && $0.owner?.id == $0.installationId })
}

@Test func loginIsRetriedAfterARestartWithAFreshProof() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    do {
        let client = try sandbox.client(proof: { _ in "first-proof" }) { request, proof in
            if request.operation == .enroll { return request.installed() }
            #expect(proof == "first-proof")
            #expect(request.expectedOwnershipVersion == 1)
            await history.record(request)
            throw Failure.offline
        }
        try client.identify(namespace: "shop", externalId: "customer")
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    #expect(try !String(contentsOf: sandbox.stateFile(), encoding: .utf8).contains("first-proof"))
    let client = try sandbox.client(proof: { _ in "second-proof" }) { request, proof in
        #expect(await history.requests == [request])
        #expect(proof == "second-proof")
        return request.installed(account, version: 2)
    }
    try await client.sync()
    #expect(client.owner?.uid == account)
    #expect(client.pendingCount == 0)
}

@Test(arguments: [true, false])
func loginThatCannotBeApprovedYetStaysPending(hasProof: Bool) async throws {
    let sandbox = Sandbox()
    let login = InstallationOperation.identify(namespace: "shop", externalId: "customer")
    let transport: Transport = { request, _ in
        if request.operation == .enroll { return request.installed() }
        #expect(request.operation == login)
        return request.installed(account, version: 2)
    }
    do {
        let client = try sandbox.client(proof: { _ in throw Failure.offline }, transport: transport)
        try client.identify(namespace: "shop", externalId: "customer")
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    if !hasProof {
        let client = try sandbox.client(transport: transport)
        await #expect(throws: PushboyError.proofRequired) { try await client.sync() }
    }
    let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
    #expect(client.pendingCount == 1)
    try await client.sync()
    #expect(client.isIdentified)
}

@Test func previousAccountIsSignedOutWhileTheNewLoginWaits() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let alice = InstallationOperation.identify(namespace: "shop", externalId: "alice")
    let bob = InstallationOperation.identify(namespace: "shop", externalId: "bob")
    let news = InstallationOperation.membership(.publicTopic("news"), subscribed: true)
    let transport: Transport = { request, _ in
        await history.record(request)
        let next = (request.expectedOwnershipVersion ?? 0) + 1
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(UUID(), version: next)
        case .logout: return request.installed(version: next)
        case .membership: return .accepted
        default: throw Failure.unexpected
        }
    }
    do {
        let client = try sandbox.client(proof: { request in
            guard request.operation == alice else { throw Failure.offline }
            return "mock-proof"
        }, transport: transport)
        try client.identify(namespace: "shop", externalId: "alice")
        try await client.sync()
        try client.identify(namespace: "shop", externalId: "bob")
        try client.setSubscription(.publicTopic("news"), subscribed: true)
        for _ in 1...2 { await #expect(throws: Failure.offline) { try await client.sync() } }
        #expect(await history.operations == [.enroll, alice, .logout])
    }
    let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
    #expect(client.pendingCount == 2)
    try await client.sync()
    #expect(await history.operations.dropFirst(3) == [bob, news])
    #expect(client.isIdentified)
}

private enum StuckCallback: CaseIterable, Sendable {
    case proof, transport
}

@Test(arguments: StuckCallback.allCases)
private func callbackThatNeverAnswersIsGivenUpAfter30Seconds(_ stuck: StuckCallback) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let clock = ManualClock()
    let history = Recorder()
    let client = try sandbox.client(clock: clock, proof: { _ in
        if stuck == .proof { await gate.pause() }
        return "mock-proof"
    }) { request, _ in
        await history.record(request)
        guard request.operation != .enroll else { return request.installed() }
        if stuck == .transport { await gate.pause() }
        return request.installed(account, version: 2)
    }
    try client.identify(namespace: "shop", externalId: "customer")
    let sync = Task { try await client.sync() }
    await gate.waitUntilPaused()
    try await clock.tick(30)
    try await eventually { clock.alarms.isEmpty }
    await #expect(throws: PushboyError.timedOut) { try await sync.value }
    #expect(client.pendingCount == 1)
    await gate.release()
    try await client.sync()
    #expect(client.owner?.uid == account)
    #expect(clock.alarms.isEmpty)
    let logins = await history.requests.dropFirst()
    #expect(logins.count == (stuck == .proof ? 1 : 2))
    #expect(logins.first == logins.last)
}

@Test func logoutDoesNotWaitForAHangingLogin() async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let stopped = Gate()
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in
        await gate.pause()
        try? await Task.sleep(nanoseconds: 5_000_000_000)
        #expect(Task.isCancelled)
        await stopped.release()
        return "late-proof"
    }) { request, proof in
        #expect(proof == nil)
        await history.record(request)
        return request.installed(version: request.operation == .enroll ? 1 : 2)
    }
    try client.identify(namespace: "shop", externalId: "customer")
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.logout()
    try await client.sync()
    try await sync.value
    await stopped.pause()
    #expect(await history.operations == [.enroll, .logout])
    #expect(client.owner?.ownershipVersion == 2)
    #expect(!client.isIdentified)
}

private enum PushFailure: CaseIterable, Sendable {
    case offline, hanging, timedOut, refused, invalidReply, secondConflict
}

@Test(arguments: PushFailure.allCases)
private func logoutGoesAheadOfARegistrationThatFails(_ failure: PushFailure) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let stuck = Gate()
    let clock = ManualClock()
    let history = Recorder()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed(account)
        case .logout: return request.installed(version: 2)
        case .register where request.owner?.uid == anonymous: return request.registered()
        default: break
        }
        if failure == .secondConflict, await history.requests.count == 2 { return .registrationConflict(current: nil) }
        await gate.pause()
        switch failure {
        case .offline: throw Failure.offline
        case .hanging, .timedOut: await stuck.pause()
        case .refused: return .rejected
        case .secondConflict: return .registrationConflict(current: nil)
        case .invalidReply: break
        }
        return .accepted
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.logout()
    await gate.release()
    if failure == .hanging { try await client.sync() }
    if failure == .timedOut { try await clock.tick(30) }
    try await sync.value
    await stuck.release()
    #expect(client.owner?.ownershipVersion == 2)
    #expect(client.registration?.valid == true)
}

@Test func requestThatIsWantedAgainAfterItWasDroppedIsSentAgain() async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let history = Recorder()
    nonisolated(unsafe) var client: PushboyClient!
    defer { client = nil }
    client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: (request.expectedOwnershipVersion ?? 0) + 1)
        case .logout: return request.installed(version: 3)
        default: break
        }
        guard await history.requests.count == 3 else { return request.registered() }
        await withTaskCancellationHandler { await gate.pause() } onCancel: {
            try? client.identify(namespace: "shop", externalId: "alice")
        }
        return .rejected
    }
    try client.identify(namespace: "shop", externalId: "alice")
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.identify(namespace: "shop", externalId: "bob")
    try await client.sync()
    try await sync.value
    #expect(client.owner?.uid == account)
    #expect(client.registration?.valid == true)
}

@Test(arguments: ["alice", "bob"])
func onlyAnotherAccountInterruptsARegistration(customer: String) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .identify(_, "alice"): return request.installed(account, version: 2)
        case .logout: return request.installed(version: 3)
        case .identify: return request.installed(UUID(), version: 4)
        case .register where request.owner?.uid == account:
            await gate.pause()
            try await Task.sleep(nanoseconds: customer == "alice" ? 20_000_000 : 5_000_000_000)
            return request.registered()
        default: return request.registered()
        }
    }
    try client.identify(namespace: "shop", externalId: "alice")
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.identify(namespace: "shop", externalId: customer)
    async let afterLogin: Void = client.sync()
    await gate.release()
    try await afterLogin
    try await sync.value
    #expect(await history.requests.count == (customer == "alice" ? 4 : 6))
    #expect(client.owner?.ownershipVersion == (customer == "alice" ? 2 : 4))
}

@Test(arguments: ["alice", "bob"])
func refusedLoginSignsOutUnlessItRepeatsTheCurrentAccount(customer: String) async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let transport: Transport = { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: 2)
        case .logout: return request.installed(UUID(), version: 3)
        case .membership: return .accepted
        default: throw Failure.unexpected
        }
    }
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
        try client.identify(namespace: "shop", externalId: "alice")
        try await client.sync()
    }
    let client = try sandbox.client(proof: { _ in nil }, transport: transport)
    let login = InstallationOperation.identify(namespace: "shop", externalId: customer)
    let news = InstallationOperation.membership(.publicTopic("news"), subscribed: true)
    try client.identify(namespace: "shop", externalId: customer)
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    await #expect(throws: PushboyError.rejected(login)) { try await client.sync() }
    #expect(client.isIdentified == (customer == "alice"))
    #expect(client.owner?.ownershipVersion == (customer == "alice" ? 2 : 3))
    #expect(client.pendingCount == (customer == "alice" ? 1 : 0))
    try await client.sync()
    #expect(await Array(history.operations.dropFirst(2)) == (customer == "alice" ? [news] : [.logout]))
}

@Test(arguments: [true, false])
func refusedLoginOfAGuestIsUndoneOnlyIfItWasSent(wasSent: Bool) async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let transport: Transport = { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .refresh: return request.installed(version: 2)
        case .logout: return request.installed(version: (request.expectedOwnershipVersion ?? 0) + 1)
        default: throw Failure.offline
        }
    }
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
        try client.logout()
        try await client.sync()
        try client.identify(namespace: "shop", externalId: "bob")
        if wasSent { await #expect(throws: Failure.offline) { try await client.sync() } }
    }
    let client = try sandbox.client(proof: { _ in " " }, transport: transport)
    let login = InstallationOperation.identify(namespace: "shop", externalId: "bob")
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    await #expect(throws: PushboyError.rejected(login)) { try await client.sync() }
    #expect(client.owner?.ownershipVersion == (wasSent ? 3 : 2))
    #expect(client.pendingCount == 0)
    #expect(await history.operations == [.enroll, .logout] + (wasSent ? [login, .refresh, .logout] : []))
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
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.logout()
    #expect(client.owner == nil)
    await gate.release()
    try await sync.value
    #expect(!client.isIdentified)
    #expect(client.owner?.ownershipVersion == 3)
}

@Test func logoutThatKeepsConflictingIsReportedAndStaysPending() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        return request.operation == .logout ? .ownershipConflict : request.installed()
    }
    try client.logout()
    await #expect(throws: PushboyError.ownershipConflict) { try await client.sync() }
    #expect(await history.operations == [.enroll, .logout, .refresh, .logout])
    #expect(client.pendingCount == 2)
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

    static let reportPermission: Change = { try $0.updateNotificationPermission(.denied) }
    static let logOut: Change = { try $0.logout() }
    static let logIn: Change = { try $0.identify(namespace: "shop", externalId: "bob") }
    static let rotate: Change = { try $0.didRegisterForRemoteNotifications(deviceToken: Data([2])) }

    static func registration(route: UUID = route, provider: String = "apns", version: Int64 = 2) -> Response {
        .registration(Registration(
            id: UUID(), providerConfigId: route, provider: provider, registrationVersion: version, valid: true
        ))
    }

    static let all = [
        InvalidReply("another installation", reportPermission) { _ in
            .installation(Installation(id: UUID(), uid: account, ownershipVersion: 2))
        },
        InvalidReply("no installation", reportPermission) { _ in .accepted },
        InvalidReply("login that stays logged out", logIn) { $0.installed(version: 3) },
        InvalidReply("login that keeps the version", logIn) {
            $0.installed($0.operation == .logout ? anonymous : account, version: 3)
        },
        InvalidReply("login that skips a version", logIn) {
            $0.installed($0.operation == .logout ? anonymous : account, version: $0.operation == .logout ? 3 : 5)
        },
        InvalidReply("repeated login for another account", { try $0.identify(namespace: "shop", externalId: "alice") }) {
            $0.installed(UUID(), version: 2)
        },
        InvalidReply("logout that keeps the account", logOut) { $0.installed(account, version: 3) },
        InvalidReply("logout that skips a version", logOut) { $0.installed(version: 4) },
        InvalidReply("token on another route", rotate) { _ in registration(route: UUID()) },
        InvalidReply("token for another provider", rotate) { _ in registration(provider: "fcm") },
        InvalidReply("token that skips a version", rotate) { _ in registration(version: 3) },
        InvalidReply("ownership conflict for a token", rotate) { _ in .ownershipConflict }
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
            case .register: return request.registered()
            default: throw Failure.unexpected
            }
        }
        try client.identify(namespace: "shop", externalId: "alice")
        try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        try await client.sync()
    }
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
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

@Test func changesFromManyThreadsAreAllKeptAndSentOnce() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await Task.yield()
        try Task.checkCancellation()
        await history.record(request)
        return request.operation == .enroll ? request.installed() : .accepted
    }
    try await withThrowingTaskGroup(of: Void.self) { group in
        for thread in 1...8 {
            group.addTask {
                for index in 1...25 {
                    try client.setSubscription(.publicTopic("\(thread)-\(index)"), subscribed: true)
                    if index.isMultiple(of: 5) { try await client.sync() }
                }
            }
        }
        try await group.waitForAll()
    }
    let operations = await history.operations
    #expect(client.pendingCount == 0)
    #expect(operations.count == 201)
    #expect(Set(operations.map { "\($0)" }).count == 201)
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
        try client.invalidateRegistration()
        try client.updateNotificationPermission(.authorized)
        try client.setSubscription(.publicTopic("news"), subscribed: true)
        #expect(client.pendingCount == 6)
    }
}
