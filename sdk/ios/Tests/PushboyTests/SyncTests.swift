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
        try await client.identify(namespace: "shop", externalId: "customer")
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
    let folder = sandbox.directory.appendingPathComponent("Pushboy")
    let files = try FileManager.default.contentsOfDirectory(at: folder, includingPropertiesForKeys: nil)
    let file = try #require(files.first { $0.pathExtension == "json" })
    #expect(try !String(contentsOf: file, encoding: .utf8).contains("first-proof"))
    let client = try sandbox.client(proof: { _ in "second-proof" }) { request, proof in
        #expect(await history.requests.last == request)
        #expect(proof == "second-proof")
        return request.installed(account, version: 2)
    }
    try await client.sync()
    #expect(await client.owner?.uid == account)
    #expect(await client.pendingCount == 0)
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
    try await client.identify(namespace: "shop", externalId: "customer")
    let sync = Task { try await client.sync() }
    await gate.waitUntilPaused()
    try await client.logout()
    await gate.release()
    try await sync.value
    #expect(await history.requests.map(\.operation) == [.enroll, .logout])
    #expect(await client.owner?.ownershipVersion == 2)
    #expect(await !client.isIdentified)
}

@Test func logoutReconcilesAmbiguousLoginAcrossRestartWithoutReplayingIt() async throws {
    let sandbox = Sandbox()
    do {
        let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
            if request.operation == .enroll { return request.installed() }
            throw Failure.offline
        }
        try await client.identify(namespace: "shop", externalId: "alice")
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        switch request.operation {
        case .refresh: return request.installed(account, version: 2)
        case .logout:
            #expect(request.expectedOwnershipVersion == 2)
            return request.installed(UUID(), version: 3)
        default: throw Failure.unexpected
        }
    }
    try await client.logout()
    try await client.sync()
    #expect(await history.requests.map(\.operation) == [.refresh, .logout])
    #expect(await client.owner?.ownershipVersion == 3)
    #expect(await !client.isIdentified)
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
    try await client.identify(namespace: "shop", externalId: "alice")
    try await client.setSubscription(.publicTopic("news"), subscribed: true)
    let sync = Task { try await client.sync() }
    await gate.waitUntilPaused()
    try await client.logout()
    #expect(await client.owner == nil)
    await gate.release()
    try await sync.value
    #expect(await !client.isIdentified)
    #expect(await client.owner?.ownershipVersion == 3)
}

@Test func conflictingIdentifyIsNeverRetriedAgainstANewOwner() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return .ownershipConflict
        case .refresh: return request.installed(account, version: 3)
        default: throw Failure.unexpected
        }
    }
    try await client.identify(namespace: "shop", externalId: "stale")
    await #expect(throws: PushboyError.ownershipConflict) { try await client.sync() }
    try await client.sync()
    #expect(await history.requests.count == 3)
    #expect(await !client.isIdentified)
}

@Test func foreignAndStaleResponsesLeaveTheRequestPending() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        if request.operation == .enroll {
            if await history.requests.count == 1 {
                return .installation(Installation(id: UUID(), uid: account, ownershipVersion: 1))
            }
            return request.installed()
        }
        return request.installed(version: await history.requests.count == 3 ? 1 : 2)
    }
    await #expect(throws: PushboyError.invalidResponse) { try await client.sync() }
    #expect(await client.owner == nil)
    try await client.logout()
    await #expect(throws: PushboyError.invalidResponse) { try await client.sync() }
    try await client.sync()
    let requests = await history.requests
    try #require(requests.count == 4)
    #expect(requests[0] == requests[1])
    #expect(requests[2] == requests[3])
    #expect(requests[1].operationId != requests[2].operationId)
}

@Test func permissionObservesLateLoginBeforeLogout() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        switch request.operation {
        case .enroll, .refresh: return request.installed()
        case .identify: throw Failure.offline
        case .permission(.denied): return request.installed(account, version: 2)
        case .logout:
            #expect(request.expectedOwnershipVersion == 2)
            return request.installed(UUID(), version: 3)
        default: throw Failure.unexpected
        }
    }
    try await client.identify(namespace: "shop", externalId: "alice")
    try await client.updateNotificationPermission(.denied)
    await #expect(throws: Failure.offline) { try await client.sync() }
    try await client.logout()
    try await client.sync()
    #expect(await client.notificationPermission == .denied)
    #expect(await client.owner?.ownershipVersion == 3)
    #expect(await !client.isIdentified)
}

@Test func permissionCannotRetargetPrivateMembershipToANewerOwner() async throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .identify: return request.installed(account, version: 2)
        case .permission: return request.installed(UUID(), version: 3)
        default: throw Failure.unexpected
        }
    }
    try await client.identify(namespace: "shop", externalId: "alice")
    try await client.sync()
    try await client.updateNotificationPermission(.authorized)
    try await client.setSubscription(.privateTopic("orders"), subscribed: true)
    try await client.sync()
    #expect(await !client.isIdentified)
    #expect(await client.pendingCount == 0)
}
