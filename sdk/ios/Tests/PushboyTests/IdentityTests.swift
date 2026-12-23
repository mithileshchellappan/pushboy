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
    let original = try #require(await a.owner)
    try await a.identify(namespace: "shop", externalId: "new")
    try await a.sync()
    #expect(await a.owner?.uid == original.uid)
    #expect(await a.isIdentified)
    for client in [a, b] {
        try await client.identify(namespace: "shop", externalId: "existing")
        try await client.sync()
        #expect(await client.owner?.uid == account)
    }
    try await a.logout()
    #expect(await a.owner == nil)
    try await a.sync()
    #expect(await a.owner?.uid != account)
    #expect(await !a.isIdentified)
    #expect(await b.owner?.uid == account)
    #expect(await b.isIdentified)
}

@Test func topicsAreOwnerScopedAndPrivateChangesRequireProof() async throws {
    let sandbox = Sandbox()
    let recorder = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, proof in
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
    await #expect(throws: PushboyError.identificationRequired) {
        try await client.setSubscription(.privateTopic("orders"), subscribed: true)
    }
    try await client.setSubscription(.publicTopic("news"), subscribed: true)
    try await client.sync()
    try await client.identify(namespace: "store", externalId: "test")
    try await client.sync()
    try await client.setSubscription(.privateTopic("orders"), subscribed: true)
    try await client.setSubscription(.privateTopic("orders"), subscribed: false)
    try await client.sync()
    let requests = await recorder.requests
    #expect(requests.map(\.operation) == [
        .membership(.publicTopic("news"), subscribed: true),
        .membership(.privateTopic("orders"), subscribed: true),
        .membership(.privateTopic("orders"), subscribed: false)
    ])
}

@Test func appIsolationAndRevocationSurviveRestart() async throws {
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
        #expect(throws: PushboyError.installationInUse) {
            _ = try sandbox.client(key: key) { _, _ in throw Failure.unexpected }
        }
        try await client.sync()
        try await client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        try await client.revoke()
        #expect(await client.owner == nil)
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    do {
        let client = try sandbox.client(key: key) { request, _ in
            #expect(request.operation == .revoke)
            #expect(await recorder.requests == [request])
            return .accepted
        }
        #expect(client.installationId == original)
        try await client.sync()
        #expect(await client.pendingCount == 0)
    }
    let revoked = try sandbox.client(key: key) { _, _ in throw Failure.unexpected }
    #expect(await revoked.isRevoked)
    await #expect(throws: PushboyError.revoked) { try await revoked.logout() }
    try await revoked.sync()
    #expect(await other.owner?.uid == anonymous)
}

@Test func invalidInputAndMissingProofNeverSendAnIdentity() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { request, _ in
        #expect(request.operation == .enroll)
        return request.installed()
    }
    await #expect(throws: PushboyError.invalidInput) {
        try await client.identify(namespace: "LEGACY", externalId: "subject")
    }
    await #expect(throws: PushboyError.proofRequired) {
        try await client.identify(namespace: "account", externalId: "subject")
    }
    await #expect(throws: PushboyError.invalidInput) {
        try await client.didRegisterForRemoteNotifications(deviceToken: Data())
    }
    try await client.sync()
    let blank = try sandbox.client(key: "other", proof: { _ in " " }) { request, _ in
        #expect(request.operation == .enroll)
        return request.installed()
    }
    try await blank.identify(namespace: "account", externalId: "subject")
    await #expect(throws: PushboyError.proofRequired) { try await blank.sync() }
}

@Test func identifyingTheSameAccountMayKeepTheCurrentVersion() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        if request.operation == .enroll { return request.installed() }
        return request.installed(account, version: 2)
    }
    for _ in 1...2 {
        try await client.identify(namespace: "shop", externalId: "customer")
        try await client.sync()
    }
    #expect(await client.owner?.ownershipVersion == 2)
    #expect(await client.isIdentified)
}

@Test func unchangedAnonymousOwnerCannotAuthorizePrivateTopics() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        request.installed()
    }
    try await client.identify(namespace: "shop", externalId: "customer")
    await #expect(throws: PushboyError.invalidResponse) { try await client.sync() }
    await #expect(throws: PushboyError.identificationRequired) {
        try await client.setSubscription(.privateTopic("orders"), subscribed: true)
    }
}
