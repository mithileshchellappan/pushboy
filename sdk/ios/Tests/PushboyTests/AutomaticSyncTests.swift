import Foundation
@testable import Pushboy
import Testing
#if os(iOS) || os(macOS)
import Network
#endif

@Test func failedChangesAreRetriedWithGrowingPauses() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        guard await history.requests.count == 9 else { throw Failure.offline }
        return request.installed()
    }
    client.syncAutomatically(onError: failures.add)
    for (count, pause) in [1, 2, 4, 8, 16, 32, 60, 60].enumerated() {
        try await eventually { failures.all.count == count + 1 }
        try await clock.skip(Double(pause))
    }
    try await eventually { client.pendingCount == 0 }
    try await client.sync()
    #expect(await history.requests.count == 9)
    #expect(await Set(history.requests.map(\.operationId)).count == 1)
    #expect(failures.all.count == 8)
    #expect(clock.alarms.isEmpty)
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    try await eventually { failures.all.count == 9 && clock.alarms == [1] }
}

@Test func newChangesWaitForThePauseAndEventsEndIt() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        throw Failure.offline
    }
    func waitForPause(_ seconds: Double, afterFailure count: Int) async throws {
        try await eventually { failures.all.count == count && clock.alarms == [seconds] }
    }
    client.syncAutomatically(onError: failures.add)
    try await waitForPause(1, afterFailure: 1)
    try await clock.skip(1)
    try await waitForPause(2, afterFailure: 2)
    try client.logout()
    try await Task.sleep(nanoseconds: 20_000_000)
    try await waitForPause(2, afterFailure: 2)
    await #expect(throws: Failure.offline) { try await client.sync() }
    try await waitForPause(4, afterFailure: 3)
    clock.wakeUp()
    try await waitForPause(1, afterFailure: 4)
    #expect(await history.requests.count == 4)
}

private enum Reaction: CaseIterable, Sendable {
    case startAgainAfterARevocation, repeatARefusedChange
}

@Test(arguments: Reaction.allCases)
private func changesInResponseToAnErrorWaitForThePause(_ reaction: Reaction) async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        if reaction == .startAgainAfterARevocation { return .revoked }
        return request.operation == .enroll ? request.installed() : .rejected
    }
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    client.syncAutomatically { [weak client] error in
        failures.add(error)
        switch reaction {
        case .startAgainAfterARevocation: try? client?.startNewInstallation()
        case .repeatARefusedChange: try? client?.setSubscription(.publicTopic("news"), subscribed: true)
        }
    }
    for (count, pause) in [1, 2, 4, 8].enumerated() {
        try await eventually { failures.all.count == count + 1 && clock.alarms == [Double(pause)] && client.pendingCount == 1 }
        #expect(await history.requests.count == (reaction == .repeatARefusedChange ? count + 2 : count + 1))
        try await clock.skip(Double(pause))
    }
}

@Test func onlyAnEventRepeatsARequestWhileItsCallbackIsStuck() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let gate = Gate()
    let history = Recorder()
    let failures = Log<any Error>()
    let stuck = InstallationOperation.permission(.denied)
    let topic = InstallationOperation.membership(.publicTopic("news"), subscribed: true)
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        guard request.operation == stuck else { return request.operation == topic ? .accepted : request.installed() }
        switch await history.operations.filter({ $0 == stuck }).count {
        case 1: await gate.pause()
        case 2: throw Failure.offline
        default: break
        }
        return request.installed()
    }
    func skipARetry(afterFailure count: Int) async throws {
        try await eventually { failures.all.count == count }
        try await clock.skip(1)
        try await eventually { failures.all.count == count + 1 && clock.alarms == [2] }
    }
    try client.updateNotificationPermission(.denied)
    client.syncAutomatically(onError: failures.add)
    await gate.waitUntilPaused()
    try await clock.tick(30)
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    try await skipARetry(afterFailure: 1)
    #expect(await history.operations == [.enroll, stuck, topic])
    clock.wakeUp()
    try await skipARetry(afterFailure: 3)
    #expect(await history.operations == [.enroll, stuck, topic, stuck])
    #expect(failures.all.map { $0 as? PushboyError } == [.timedOut, .timedOut, nil, .timedOut])
    await gate.release()
    try await eventually {
        clock.wakeSleepers { _ in true }
        return client.pendingCount == 0
    }
    #expect(await history.operations == [.enroll, stuck, topic, stuck, stuck])
}

@Test(arguments: [true, false])
func eventOrSyncDuringARetryRepeatsAStuckRequest(isEvent: Bool) async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let (stuckGate, topicGate) = (Gate(), Gate())
    let history = Recorder()
    let failures = Log<any Error>()
    let stuck = InstallationOperation.permission(.denied)
    let topic = InstallationOperation.membership(.publicTopic("news"), subscribed: true)
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        if request.operation == topic {
            await topicGate.pause()
            return .accepted
        }
        if await history.requests.count == 2 { await stuckGate.pause() }
        return request.installed()
    }
    try client.updateNotificationPermission(.denied)
    client.syncAutomatically(onError: failures.add)
    await stuckGate.waitUntilPaused()
    try await clock.tick(30)
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    try await eventually { failures.all.count == 1 }
    try await clock.skip(1)
    await topicGate.waitUntilPaused()
    let sync = isEvent ? nil : topicGate.sync(client)
    if isEvent { clock.wakeUp() }
    try await Task.sleep(nanoseconds: 20_000_000)
    await topicGate.release()
    try await sync?.value
    try await eventually { client.pendingCount == 0 }
    #expect(await history.operations == [.enroll, stuck, topic, stuck])
    await stuckGate.release()
}

@Test func requestInterruptedByALogoutDuringARetryIsRepeatedAtOnce() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let gate = Gate()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        switch await history.requests.count {
        case 1: throw Failure.offline
        case 3: await gate.pause()
        default: break
        }
        return request.installed(version: await history.operations.contains(.logout) ? 2 : 1)
    }
    try client.updateNotificationPermission(.denied)
    client.syncAutomatically(onError: failures.add)
    try await eventually { failures.all.count == 1 && clock.alarms == [1] }
    try await clock.skip(1)
    await gate.waitUntilPaused()
    try client.logout()
    try await eventually { client.pendingCount == 0 }
    #expect(await history.operations == [.enroll, .enroll, .permission(.denied), .logout, .permission(.denied)])
    #expect(failures.all.count == 1)
    await gate.release()
}

@Test(arguments: [true, false])
func logoutDoesNotWaitForAStuckLogin(isTimeUp: Bool) async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let gate = Gate()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock, proof: { _ in
        await gate.pause()
        return "late-proof"
    }) { request, _ in
        await history.record(request)
        return request.installed(version: request.operation == .enroll ? 1 : 2)
    }
    try client.identify(namespace: "shop", externalId: "customer")
    client.syncAutomatically(onError: failures.add)
    await gate.waitUntilPaused()
    if isTimeUp {
        try await clock.tick(30)
        try await eventually { failures.all.count == 1 }
        try await clock.skip(1)
        try await eventually { clock.alarms == [2] }
    }
    try client.logout()
    if isTimeUp { try await clock.skip(2) }
    try await eventually { client.pendingCount == 0 }
    #expect(await history.operations == [.enroll, .logout])
    await gate.release()
}

@Test func pauseThatEndsTogetherWithAnEventStartsNothing() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let gate = Gate()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        if await history.requests.count == 3 { await gate.pause() }
        throw Failure.offline
    }
    client.syncAutomatically(onError: failures.add)
    try await eventually { failures.all.count == 1 && clock.alarms == [1] }
    try await clock.skip(1)
    try await eventually { failures.all.count == 2 && clock.alarms == [2] }
    clock.ignoresCancellation = true
    clock.wakeUp()
    await gate.waitUntilPaused()
    clock.ignoresCancellation = false
    await gate.release()
    try await eventually { failures.all.count == 3 && clock.alarms.sorted() == [1, 2] }
    try await clock.skip(2)
    try await Task.sleep(nanoseconds: 20_000_000)
    #expect(clock.alarms == [1])
    #expect(await history.requests.count == 3)
    #expect(client.pendingCount == 1)
}

@Test func automaticSyncTakesOverARunningSync() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let gate = Gate()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { _, _ in
        await gate.pause()
        throw Failure.offline
    }
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    client.syncAutomatically(onError: failures.add)
    try await eventually { clock.isObserved }
    await gate.release()
    await #expect(throws: Failure.offline) { try await sync.value }
    try await eventually { failures.all.count == 1 && clock.alarms == [1] }
}

@Test func revocationByTheServerIsReportedAtEveryEventUntilTheAppResponds() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        return await history.requests.count == 1 ? .revoked : request.installed()
    }
    client.syncAutomatically(onError: failures.add)
    for count in 1...3 {
        if count > 1 { clock.wakeUp() }
        try await eventually { failures.all.count == count }
        try await clock.skip(1)
        try await Task.sleep(nanoseconds: 20_000_000)
        #expect(clock.alarms.isEmpty)
        #expect(failures.all.count == count)
    }
    #expect(failures.all.allSatisfy { $0 as? PushboyError == .revoked })
    try client.startNewInstallation()
    try await eventually { client.owner != nil }
    #expect(await history.requests.count == 2)
}

@Test func changesAreSentWithoutCallingSync() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock, proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        switch request.operation {
        case .identify: return request.installed(account, version: 2)
        case .revoke: return .accepted
        default: return request.installed()
        }
    }
    try client.identify(namespace: "shop", externalId: "alice")
    try await Task.sleep(nanoseconds: 20_000_000)
    #expect(await history.requests.isEmpty)
    client.syncAutomatically(onError: failures.add)
    try await eventually { client.isIdentified }
    try client.revoke()
    try await eventually { client.pendingCount == 0 }
    try client.startNewInstallation()
    try await eventually { client.owner?.uid == anonymous }
    #expect(await history.operations == [.enroll, .identify(namespace: "shop", externalId: "alice"), .revoke, .enroll])
    #expect(failures.all.isEmpty)
}

@Test func refusedChangesDoNotStopTheOthersAndAreAllReported() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: return request.installed()
        case .membership(.publicTopic("news"), _): return .accepted
        default: return .rejected
        }
    }
    let topics = ["a", "b", "news"]
    for topic in topics { try client.setSubscription(.publicTopic(topic), subscribed: true) }
    client.syncAutomatically(onError: failures.add)
    try await eventually { failures.all.count == 2 }
    #expect(client.pendingCount == 0)
    #expect(await history.requests.count == 4)
    let refused = topics.dropLast().map { PushboyError.rejected(.membership(.publicTopic($0), subscribed: true)) }
    #expect(failures.all as? [PushboyError] == refused)
}

@Test func refusedLoginIsReportedTogetherWithTheErrorThatEndsTheRun() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let gate = Gate()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock, proof: { _ in nil }) { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll: await gate.pause()
        case .permission: throw Failure.offline
        default: break
        }
        return request.installed(version: request.operation == .logout ? 2 : 1)
    }
    try client.identify(namespace: "shop", externalId: "customer")
    try client.updateNotificationPermission(.denied)
    let sync = gate.sync(client)
    await gate.waitUntilPaused()
    client.syncAutomatically(onError: failures.add)
    try await eventually { clock.isObserved }
    await gate.release()
    let refusal = PushboyError.rejected(.identify(namespace: "shop", externalId: "customer"))
    await #expect(throws: refusal) { try await sync.value }
    #expect(failures.all.map { $0 as? PushboyError } == [refusal, nil])
    #expect(await history.operations == [.enroll, .refresh, .logout, .permission(.denied)])
}

@Test func conflictsWaitForThePauseAndDoNotStopTheOtherChanges() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let history = Recorder()
    let failures = Log<any Error>()
    let client = try sandbox.client(clock: clock) { request, _ in
        await history.record(request)
        switch request.operation {
        case .membership, .logout: return .ownershipConflict
        default: return request.installed()
        }
    }
    try client.setSubscription(.publicTopic("news"), subscribed: true)
    try client.updateNotificationPermission(.denied)
    client.syncAutomatically(onError: failures.add)
    try await eventually { failures.all.count == 1 && client.pendingCount == 0 }
    #expect(await history.requests.count == 4)
    try client.logout()
    for (count, pause) in [1, 2, 4].enumerated() {
        try await clock.skip(Double(pause))
        try await eventually { failures.all.count == count + 2 && clock.alarms == [Double(pause * 2)] }
        #expect(await history.requests.count == 7 + count * 4)
    }
    #expect(failures.all.allSatisfy { $0 as? PushboyError == .ownershipConflict })
}

@Test func aReleasedClientCancelsItsNextAttempt() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let failures = Log<any Error>()
    var client: PushboyClient? = try sandbox.client(clock: clock) { _, _ in throw Failure.offline }
    client?.syncAutomatically(onError: failures.add)
    try await eventually { failures.all.count == 1 && clock.alarms == [1] }
    client = nil
    try await eventually { clock.alarms.isEmpty }
}

@Test func aClientReleasedByItsClosureReportsNothingMore() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let failures = Log<any Error>()
    nonisolated(unsafe) var client: PushboyClient?
    client = try sandbox.client(clock: clock) { request, _ in
        request.operation == .enroll ? request.installed() : .rejected
    }
    for topic in ["a", "b"] { try client?.setSubscription(.publicTopic(topic), subscribed: true) }
    client?.syncAutomatically { error in
        failures.add(error)
        client = nil
    }
    try await eventually { !failures.all.isEmpty }
    try await Task.sleep(nanoseconds: 20_000_000)
    #expect(failures.all.count == 1)
    #expect(clock.alarms.isEmpty)
}

@Test func aReleasedClientCancelsItsRequestAndLeavesItsStateToTheNextOne() async throws {
    let sandbox = Sandbox()
    let clock = ManualClock()
    let failures = Log<any Error>()
    let cancelled = Log<Void>()
    var gate: Gate? = Gate()
    let usedByTheSDK = Weak(object: gate)
    var client: PushboyClient? = try sandbox.client(clock: clock) { [gate] request, _ in
        await withTaskCancellationHandler { await gate?.pause() } onCancel: { cancelled.add(()) }
        return request.installed(account, version: 7)
    }
    client?.syncAutomatically(onError: failures.add)
    await gate?.waitUntilPaused()
    client = nil
    let next = try sandbox.client(clock: clock) { request, _ in request.installed() }
    try await eventually { !cancelled.all.isEmpty }
    try await next.sync()
    await gate?.release()
    gate = nil
    try await eventually { usedByTheSDK.object == nil }
    #expect(try String(contentsOf: sandbox.stateFile(), encoding: .utf8).contains(anonymous.uuidString))
    #expect(failures.all.isEmpty)
}

private actor UnreliableServer {
    private var random: SeededGenerator
    private var backend = Backend()
    private var isReliable = false
    private var held: [CheckedContinuation<Void, Never>] = []

    init(seed: UInt64) {
        random = SeededGenerator(seed: seed)
    }

    func roll(_ sides: Int) -> Int {
        Int.random(in: 1...sides, using: &random)
    }

    func recover() {
        isReliable = true
        for answer in held { answer.resume() }
    }

    func respond(to request: Request) async throws -> Response {
        if !isReliable, roll(3) == 1 { throw Failure.offline }
        let response = backend.respond(to: request)
        if !isReliable, roll(4) == 1 { await withCheckedContinuation { held.append($0) } }
        if !isReliable, roll(3) == 1 { throw Failure.offline }
        return response
    }
}

@Test func waitingChangesAlwaysHaveANextAttempt() async throws {
    for seed in 1...40 {
        let sandbox = Sandbox()
        let clock = ManualClock()
        let server = UnreliableServer(seed: UInt64(seed))
        var client: PushboyClient!
        for _ in 1...30 {
            switch await server.roll(6) {
            case 1: try client?.logout()
            case 2: try client?.didRegisterForRemoteNotifications(deviceToken: Data([1]))
            case 3: try client?.setSubscription(.publicTopic("\(await server.roll(4))"), subscribed: true)
            case 4: clock.wakeUp()
            case 5: clock.wakeSleepers { _ in true }
            default: client = nil
            }
            guard client == nil else { continue }
            client = try sandbox.client(clock: clock) { request, _ in try await server.respond(to: request) }
            client.syncAutomatically { _ in }
        }
        await server.recover()
        try await eventually("Changes wait without a next attempt, seed \(seed)") {
            clock.wakeSleepers { _ in true }
            return client.pendingCount == 0
        }
    }
}

#if os(iOS) || os(macOS)
@Test func theSystemClockAndReturningToTheAppDriveTheSync() async throws {
    let sandbox = Sandbox()
    let failures = Log<any Error>()
    let start = Date()
    let client = try sandbox.client { _, _ in
        guard start.timeIntervalSinceNow < -0.5 else { throw Failure.offline }
        return .revoked
    }
    client.syncAutomatically(onError: failures.add)
    try await eventually { client.isRevoked }
    #expect(failures.all.count < 8)
    for _ in 1...3 {
        let reports = failures.all.count
        NotificationCenter.default.post(name: returnedToApp, object: nil)
        try await eventually { failures.all.count > reports }
    }
}

@Test func theNetworkAndReturningToTheAppWakeTheClientUntilItIsReleased() async throws {
    let notifications = NotificationCenter()
    var loopback: NWPathMonitor! = NWPathMonitor(requiredInterfaceType: .loopback)
    var wakes: Log<Void>? = Log()
    let held = Weak(object: wakes)
    var wakeUps: AppWakeUps? = AppWakeUps(network: loopback, notifications: notifications) { [wakes] in wakes?.add(()) }
    try await eventually { loopback.currentPath.status == .satisfied }
    let (online, offline) = (loopback.currentPath, NWPathMonitor().currentPath)
    loopback.queue?.sync { for path in [online, offline, online, online] { loopback.pathUpdateHandler?(path) } }
    #expect(held.object?.all.count == 1)
    notifications.post(name: returnedToApp, object: nil)
    #expect(held.object?.all.count == 2)
    withExtendedLifetime(wakeUps) { wakes = nil }
    (wakeUps, loopback) = (nil, nil)
    try await eventually { held.object == nil }
}

@Test func onlyANewConnectionWakesTheClient() {
    var (connection, offline) = (Connection(), Connection())
    let wakes = ["en0", "en0", nil, nil, "en0", "pdp_ip0", "pdp_ip0"].map { connection.isNew(on: $0) }
    #expect(wakes == [false, false, false, false, true, true, false])
    #expect([nil, "en0"].map { offline.isNew(on: $0) } == [false, true])
}
#endif
