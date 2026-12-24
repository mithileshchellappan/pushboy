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
        case .identify: return request.installed(account, version: 2)
        case .membership: return .accepted
        default: throw Failure.unexpected
        }
    }
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
        try client.identify(namespace: "shop", externalId: "alice")
        try await client.sync()
        try client.setSubscription(.privateTopic("orders"), subscribed: true)
    }
    let client = try sandbox.client(proof: { _ in "mock-proof" }, transport: transport)
    try client.identify(namespace: "shop", externalId: "alice")
    #expect(client.isIdentified)
    #expect(client.owner?.uid == account)
    try await client.sync()
    #expect(client.isIdentified)
    #expect(await Set(history.operations.map { "\($0)" }).count == 3)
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
    try client.identify(namespace: "shop", externalId: "alice")
    try await client.sync()
    try client.setSubscription(.publicTopic("alice"), subscribed: true)
    try client.logout()
    try client.setSubscription(.publicTopic("guest"), subscribed: true)
    try client.identify(namespace: "shop", externalId: "bob")
    try client.setSubscription(.publicTopic("bob"), subscribed: true)
    try client.identify(namespace: "shop", externalId: "carol")
    try client.setSubscription(.publicTopic("carol"), subscribed: true)
    try await client.sync()
    #expect(await Array(history.operations.dropFirst(2)) == [
        .logout,
        .membership(.publicTopic("guest"), subscribed: true),
        .identify(namespace: "shop", externalId: "carol"),
        .membership(.publicTopic("carol"), subscribed: true)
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

@Test(arguments: [true, false])
func ownerReplacedDuringAnotherChangeNeverReceivesItsTopics(hostLogsOut: Bool) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: 2)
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
    let sync = Task { try await client.sync() }
    await gate.waitUntilPaused()
    if hostLogsOut { try client.logout() } else { try client.setSubscription(.privateTopic("orders"), subscribed: true) }
    await gate.release()
    if hostLogsOut {
        try await sync.value
    } else {
        await #expect(throws: PushboyError.ownershipConflict) { try await sync.value }
    }
    #expect(client.owner?.ownershipVersion == (hostLogsOut ? 4 : 3))
    #expect(client.notificationPermission == .authorized)
    #expect(client.pendingCount == 0)
}

@Test func revokedInstallationStaysRevokedUntilAnotherIsStarted() async throws {
    let sandbox = Sandbox()
    let recorder = Recorder()
    let other = try sandbox.client(key: "Shop") { request, _ in
        #expect(request.publicAppKey == "Shop")
        return request.installed()
    }
    try await other.sync()
    let key = "shop"
    let original: UUID
    do {
        let client = try sandbox.client(key: key) { request, _ in
            #expect(request.publicAppKey == key)
            if request.operation == .enroll { return request.installed() }
            await recorder.record(request)
            throw Failure.offline
        }
        original = client.installationId
        #expect(original != other.installationId)
        try await client.sync()
        #expect(throws: PushboyError.installationInUse) { try client.startNewInstallation() }
        try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        try client.revoke()
        #expect(client.owner == nil)
        await #expect(throws: Failure.offline) { try await client.sync() }
        #expect(throws: PushboyError.installationInUse) { try client.startNewInstallation() }
    }
    let client = try sandbox.client(key: key) { request, _ in
        if request.operation == .enroll { return request.installed() }
        #expect(await recorder.requests == [request])
        return .accepted
    }
    #expect(client.installationId == original)
    #expect(client.isRevoked)
    try client.revoke()
    try await client.sync()
    #expect(throws: PushboyError.revoked) { try client.logout() }
    try client.startNewInstallation()
    try await client.sync()
    #expect(client.installationId != original)
    #expect(client.owner?.uid == anonymous)
    #expect(other.owner?.uid == anonymous)
}

@Test func invalidInputAndMissingProofNeverSendAnIdentity() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { request, _ in
        #expect(request.operation == .enroll)
        return request.installed()
    }
    #expect(throws: PushboyError.invalidInput) { try client.identify(namespace: "LEGACY", externalId: "subject") }
    #expect(throws: PushboyError.proofRequired) { try client.identify(namespace: "account", externalId: "subject") }
    #expect(throws: PushboyError.invalidInput) { try client.didRegisterForRemoteNotifications(deviceToken: Data()) }
    #expect(throws: PushboyError.invalidInput) { try client.setSubscription(.publicTopic(".."), subscribed: true) }
    #expect(throws: PushboyError.invalidInput) {
        _ = try sandbox.client(key: " ") { _, _ in throw Failure.unexpected }
    }
    try await client.sync()
}
