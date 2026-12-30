import Foundation
import Pushboy
import Testing

@Test func offlineRestartRetriesTheSameEnrollment() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    do {
        let client = try sandbox.client { request in
            await history.record(request)
            throw Failure.offline
        }
        await #expect(throws: Failure.offline) { try await client.sync() }
        #expect(client.owner == nil)
    }
    let client = try sandbox.client { request in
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
    let client = try sandbox.client { request in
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
    let client = try sandbox.client { _ in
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
    let client = try sandbox.client { request in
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

@Test func refusedRequestsStayPending() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client { request in
        await history.record(request)
        guard await history.requests.count.isMultiple(of: 2) else { return .rejected }
        return request.operation == .enroll ? request.installed() : .accepted
    }
    await #expect(throws: PushboyError.rejected(.enroll)) { try await client.sync() }
    try await client.sync()
    try client.revoke()
    await #expect(throws: PushboyError.rejected(.revoke)) { try await client.sync() }
    try await client.sync()
    #expect(await history.operations == [.enroll, .enroll, .revoke, .revoke])
    #expect(client.pendingCount == 0)
}

@Test(arguments: [true, false])
func revocationReplacesAnEnrollmentInFlight(enrollmentSucceeds: Bool) async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let history = Recorder()
    let client = try sandbox.client { request in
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
        let client = try sandbox.client { request in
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
    let client = try sandbox.client { request in
        if request.operation == .enroll { return request.installed() }
        #expect(await history.requests == [request])
        return .revoked
    }
    #expect(client.installationId == original)
    #expect(client.isRevoked)
    try client.revoke()
    try await client.sync()
    try client.startNewInstallation()
    try await client.sync()
    #expect(client.installationId != original)
    #expect(client.owner?.uid == anonymous)
}

@Test func revocationByTheServerIsReportedUntilTheAppResponds() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let transport: Transport = { request in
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

@Test func everyAppAndPhoneHasItsOwnInstallation() async throws {
    let phone = Sandbox()
    let otherPhone = Sandbox()
    func client(_ sandbox: Sandbox, _ key: String) throws -> PushboyClient {
        try sandbox.client(key: key) { request in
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
