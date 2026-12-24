import Foundation
import Pushboy
import Testing

@Test func accountSwitchingAndLogoutAffectOnlyOneInstallation() async throws {
    let first = Sandbox()
    let second = Sandbox()
    let proof: BackendProof = { request in
        #expect(request.publicAppKey == "shop")
        #expect(request.expectedOwnershipVersion == request.owner?.ownershipVersion)
        return "mock-proof"
    }
    let transport: Transport = { request, authorization in
        switch request.operation {
        case .enroll:
            #expect(authorization == nil)
            return request.installed(UUID())
        case .identify("shop", let externalId):
            #expect(authorization == "mock-proof")
            let owner = try #require(request.owner)
            let uid = externalId == "existing" ? account : owner.uid
            return request.installed(uid, version: owner.ownershipVersion + 1)
        case .logout:
            #expect(authorization == nil)
            #expect(request.expectedOwnershipVersion == 3)
            return request.installed(UUID(), version: 4)
        default:
            throw Failure.unexpected
        }
    }
    let a = try first.client(key: "shop", proof: proof, transport: transport)
    let b = try second.client(key: "shop", proof: proof, transport: transport)
    #expect(a.installationId != b.installationId)
    try await a.sync()
    let original = try #require(a.owner)
    try a.identify(namespace: "shop", externalId: "new")
    try await a.sync()
    #expect(a.owner?.uid == original.uid)
    #expect(a.isIdentified)
    for client in [a, b] {
        try client.identify(namespace: "shop", externalId: "existing")
        try await client.sync()
        #expect(client.owner?.uid == account)
    }
    try a.logout()
    #expect(a.owner == nil)
    try await a.sync()
    #expect(a.owner?.uid != account)
    #expect(!a.isIdentified)
    #expect(b.owner?.uid == account)
    #expect(b.isIdentified)
}

@Test func topicsAreOwnerScopedAndPrivateChangesRequireProof() async throws {
    let sandbox = Sandbox()
    let recorder = Recorder()
    let transport: Transport = { request, proof in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify:
            #expect(proof == "mock-proof")
            return request.installed(account, version: 2)
        case .membership(.publicTopic("news"), _):
            #expect(request.owner?.uid == anonymous)
            #expect(proof == nil)
        case .membership(.privateTopic("orders"), _):
            #expect(request.owner?.uid == account)
            #expect(request.expectedOwnershipVersion == 2)
            #expect(proof == "mock-proof")
        default: throw Failure.unexpected
        }
        await recorder.record(request)
        return .accepted
    }
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
        #expect(throws: PushboyError.identificationRequired) {
            try client.setSubscription(.privateTopic("orders"), subscribed: true)
        }
        try client.setSubscription(.publicTopic("news"), subscribed: true)
        try client.identify(namespace: "store", externalId: "test")
        try await client.sync()
        try client.setSubscription(.privateTopic("orders"), subscribed: true)
        try client.setSubscription(.privateTopic("orders"), subscribed: false)
        try await client.sync()
    }
    #expect(await recorder.operations == [
        .membership(.publicTopic("news"), subscribed: true),
        .membership(.privateTopic("orders"), subscribed: true),
        .membership(.privateTopic("orders"), subscribed: false)
    ])
    let clientWithoutProof = try sandbox.client(transport: transport)
    #expect(clientWithoutProof.isIdentified)
    #expect(throws: PushboyError.proofRequired) {
        try clientWithoutProof.setSubscription(.privateTopic("orders"), subscribed: true)
    }
}

@Test func relaunchingOfflineWithTheSameAccountKeepsItsIdentityAndSubscriptions() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let transport: Transport = { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .identify, .permission: return request.installed(account, version: 2)
        case .membership: return .accepted
        default: throw Failure.unexpected
        }
    }
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
        try client.identify(namespace: "shop", externalId: "alice")
        try await client.sync()
        try client.setSubscription(.privateTopic("orders"), subscribed: true)
        try client.updateNotificationPermission(.authorized)
    }
    let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
    try client.identify(namespace: "shop", externalId: "alice")
    #expect(client.isIdentified)
    #expect(client.owner?.uid == account)
    try await client.sync()
    #expect(client.isIdentified)
    #expect(await Set(history.operations.map { "\($0)" }).count == 4)
    #expect(await history.operations.contains(.membership(.privateTopic("orders"), subscribed: true)))
}

@Test func leavingAnAccountDropsOnlyItsOwnUnsentSubscriptions() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        let next = (request.expectedOwnershipVersion ?? 0) + 1
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: next)
        case .logout: return request.installed(UUID(), version: next)
        case .membership: return .accepted
        default: throw Failure.unexpected
        }
    }
    let news = InstallationOperation.membership(.publicTopic("news"), subscribed: true)
    func subscribe() throws { try client.setSubscription(.publicTopic("news"), subscribed: true) }
    try client.identify(namespace: "shop", externalId: "alice")
    try await client.sync()
    try subscribe()
    try client.logout()
    #expect(!client.isIdentified)
    #expect(throws: PushboyError.identificationRequired) {
        try client.setSubscription(.privateTopic("orders"), subscribed: true)
    }
    try subscribe()
    try client.identify(namespace: "shop", externalId: "bob")
    try subscribe()
    try client.identify(namespace: "shop", externalId: "carol")
    try subscribe()
    try await client.sync()
    #expect(await Array(history.operations.dropFirst(2)) == [
        .logout, news, .identify(namespace: "shop", externalId: "carol"), news
    ])
}

@Test func ownerReplacedElsewhereIsReportedOnceAndItsChangesAreDropped() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: 2)
        case .membership: return .ownershipConflict
        case .refresh: return request.installed(UUID(), version: 3)
        default: throw Failure.unexpected
        }
    }
    let orders = InstallationOperation.membership(.privateTopic("orders"), subscribed: true)
    try client.identify(namespace: "shop", externalId: "alice")
    try await client.sync()
    try client.setSubscription(.privateTopic("orders"), subscribed: true)
    try client.setSubscription(.privateTopic("returns"), subscribed: true)
    await #expect(throws: PushboyError.ownershipConflict) { try await client.sync() }
    #expect(!client.isIdentified)
    try await client.sync()
    #expect(await history.operations == [
        .enroll, .identify(namespace: "shop", externalId: "alice"), orders, .refresh
    ])
    #expect(!client.isIdentified)
    #expect(client.owner?.ownershipVersion == 3)
}

@Test func ownerReplacedBeforeARepeatedLoginIsReported() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify where request.expectedOwnershipVersion == 1: return request.installed(account, version: 2)
        case .identify: return .ownershipConflict
        case .refresh: return request.installed(UUID(), version: 3)
        default: throw Failure.unexpected
        }
    }
    try client.identify(namespace: "shop", externalId: "alice")
    try await client.sync()
    try client.identify(namespace: "shop", externalId: "alice")
    try client.setSubscription(.privateTopic("orders"), subscribed: true)
    await #expect(throws: PushboyError.ownershipConflict) { try await client.sync() }
    #expect(client.owner?.ownershipVersion == 3)
    #expect(!client.isIdentified)
    #expect(client.pendingCount == 0)
}

private enum HostChange: CaseIterable, Sendable {
    case nothing, topic, topicThenLogin, logout
}

@Test(arguments: HostChange.allCases)
private func ownerReplacedDuringAnotherChangeNeverReceivesItsTopics(_ change: HostChange) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: request.owner?.ownershipVersion == 1 ? 2 : 4)
        case .permission:
            await gate.pause()
            return request.installed(UUID(), version: 3)
        case .logout: return request.installed(UUID(), version: 4)
        default: throw Failure.unexpected
        }
    }
    try client.identify(namespace: "shop", externalId: "alice")
    try await client.sync()
    try client.updateNotificationPermission(.authorized)
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    switch change {
    case .nothing: break
    case .topic: try client.setSubscription(.privateTopic("orders"), subscribed: true)
    case .topicThenLogin:
        try client.setSubscription(.privateTopic("orders"), subscribed: true)
        try client.identify(namespace: "shop", externalId: "alice")
    case .logout: try client.logout()
    }
    await gate.release()
    if change == .logout {
        try await sync.value
    } else {
        await #expect(throws: PushboyError.ownershipConflict) { try await sync.value }
    }
    #expect(client.notificationPermission == .authorized)
    try await client.sync()
    #expect(client.owner?.ownershipVersion == (change == .nothing || change == .topic ? 3 : 4))
    #expect(client.isIdentified == (change == .topicThenLogin))
}

@Test func invalidInputAndMissingProofNeverSendAnIdentity() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { request, _ in
        #expect(request.operation == .enroll)
        return request.installed()
    }
    func text(_ count: Int) -> String {
        String(repeating: "e\u{301}", count: count / 2) + String(repeating: "e", count: count % 2)
    }
    for namespace in ["", " ", "a\0", "LEGACY", text(129)] {
        #expect(throws: PushboyError.invalidInput) { try client.identify(namespace: namespace, externalId: "subject") }
    }
    for externalId in ["", " ", "a\0", text(513)] {
        #expect(throws: PushboyError.invalidInput) { try client.identify(namespace: "account", externalId: externalId) }
    }
    for topic in ["", " ", "a\0", ".", "..", text(129)] {
        #expect(throws: PushboyError.invalidInput) { try client.setSubscription(.publicTopic(topic), subscribed: true) }
    }
    for token in [Data(), Data(count: 2049)] {
        #expect(throws: PushboyError.invalidInput) { try client.didRegisterForRemoteNotifications(deviceToken: token) }
    }
    #expect(throws: PushboyError.proofRequired) { try client.identify(namespace: text(128), externalId: text(512)) }
    try await client.sync()
    try client.setSubscription(.publicTopic(text(128)), subscribed: true)
    try client.didRegisterForRemoteNotifications(deviceToken: Data(count: 2048))
}
