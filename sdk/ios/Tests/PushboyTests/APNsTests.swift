import Foundation
import Pushboy
import Testing

@Test func concurrentSyncSerializesDuplicateCallbacksAndRotationWhileDenied() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let gate = Gate()
    let first = UUID()
    let second = UUID()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll, .permission(.denied): return request.installed()
        case .register(let endpoint) where endpoint.token == "000aff":
            #expect(request.expectedRegistrationId == nil)
            #expect(request.expectedRegistrationVersion == 0)
            await gate.pause()
            return request.registered(first)
        case .register(let endpoint) where endpoint.token == "fe":
            #expect(request.expectedRegistrationId == first)
            #expect(request.expectedRegistrationVersion == 1)
            return request.registered(second)
        default: throw Failure.unexpected
        }
    }
    let bytes = Data([0, 10, 255])
    try client.updateNotificationPermission(.denied)
    try client.didRegisterForRemoteNotifications(deviceToken: bytes)
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.didRegisterForRemoteNotifications(deviceToken: bytes)
    try client.didRegisterForRemoteNotifications(deviceToken: Data([254]))
    async let concurrent: Void = client.sync()
    #expect(client.pendingCount == 2)
    await gate.release()
    try await concurrent
    try await sync.value
    try client.didRegisterForRemoteNotifications(deviceToken: Data([254]))
    #expect(client.pendingCount == 0)
    #expect(client.registration?.id == second)
    #expect(client.notificationPermission == .denied)
    #expect(client.owner?.ownershipVersion == 1)
    let requests = await history.requests
    #expect(requests.count == 4)
    #expect(Set(requests.map(\.operationId)).count == 4)
}

@Test func unclaimableEndpointWaitsForTheAccountThatHoldsIt() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let source = ClaimSource(registrationId: UUID(), registrationVersion: 1, ownershipVersion: 1)
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll, .permission: return request.installed()
        case .register: return request.owner?.uid == account ? .bound(source) : .registrationConflict(current: nil)
        case .identify: return request.installed(account, version: 2)
        case .claim: return request.registered()
        default: throw Failure.unexpected
        }
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    try client.updateNotificationPermission(.authorized)
    await #expect(throws: PushboyError.registrationConflict) { try await client.sync() }
    #expect(client.notificationPermission == .authorized)
    #expect(client.pendingCount == 1)
    #expect(await history.requests.count == 4)
    try client.identify(namespace: "shop", externalId: "returning")
    try await client.sync()
    #expect(client.registration?.valid == true)
    #expect(client.pendingCount == 0)
}

@Test(arguments: [true, false])
func tokenRotationSupersedesDefinitivelyRejectedClaims(duringClaim: Bool) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let source = ClaimSource(registrationId: UUID(), registrationVersion: 1, ownershipVersion: 1)
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .register(let endpoint) where endpoint.token == "01":
            await history.record(request)
            if !duringClaim { await gate.pause() }
            return .bound(source)
        case .claim where duringClaim:
            await gate.pause()
            return .registrationConflict(current: nil)
        case .register: return request.registered()
        default: throw Failure.unexpected
        }
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
    await gate.release()
    try await sync.value
    #expect(client.registration?.valid == true)
    #expect(client.pendingCount == 0)
    #expect(await history.requests.count == 1)
}

@Test func loginDuringARefusedClaimUsesTheCurrentOwner() async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let source = ClaimSource(registrationId: UUID(), registrationVersion: 1, ownershipVersion: 1)
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .register: return request.owner?.uid == account ? request.registered() : .bound(source)
        case .claim:
            await gate.pause()
            return .registrationConflict(current: nil)
        case .refresh: return request.installed(UUID(), version: 2)
        case .identify where request.expectedOwnershipVersion == 2: return request.installed(account, version: 3)
        default: throw Failure.unexpected
        }
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    try client.identify(namespace: "shop", externalId: "alice")
    await gate.release()
    try await sync.value
    #expect(client.isIdentified)
    #expect(client.registration?.valid == true)
}

@Test func confirmedTokenIsSentAgainAfterTheServerReportsAnotherRegistration() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        if request.operation == .enroll || request.operation == .refresh { return request.installed() }
        await history.record(request)
        switch await history.requests.count {
        case 2: return .registrationConflict(UUID(), version: 5, valid: true)
        case 3: return .rejected
        default: return request.registered()
        }
    }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    try await client.sync()
    try client.invalidateRegistration()
    await #expect(throws: PushboyError.rejected(.invalidateRegistration)) { try await client.sync() }
    try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
    try await client.sync()
    #expect(client.registration?.registrationVersion == 6)
}

@Test func repeatedClaimConflictsStopAndResumeAfterRestart() async throws {
    let sandbox = Sandbox()
    let source = ClaimSource(registrationId: UUID(), registrationVersion: 1, ownershipVersion: 1)
    let history = Recorder()
    do {
        let client = try sandbox.client { request, _ in
            if request.operation == .enroll || request.operation == .refresh { return request.installed() }
            await history.record(request)
            if case .register = request.operation { return .bound(source) }
            return .registrationConflict(current: nil)
        }
        try client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        await #expect(throws: PushboyError.registrationConflict) { try await client.sync() }
    }
    let attempts = await history.requests
    try #require(attempts.count == 4)
    let client = try sandbox.client { request, _ in
        if request.operation == .refresh { return request.installed() }
        #expect(request.operation == attempts[0].operation)
        #expect(!attempts.contains { $0.operationId == request.operationId })
        #expect(request.expectedRegistrationVersion == 0)
        return request.registered()
    }
    try await client.sync()
    #expect(client.registration?.valid == true)
}
