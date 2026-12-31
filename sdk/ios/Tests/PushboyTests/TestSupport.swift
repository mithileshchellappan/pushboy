import Foundation
@testable import Pushboy
import Testing

let route = UUID(uuidString: "aaaa0000-0000-4000-8000-000000000001")!
let anonymous = UUID(uuidString: "bbbb0000-0000-4000-8000-000000000001")!
let account = UUID(uuidString: "cccc0000-0000-4000-8000-000000000001")!

enum Failure: Error {
    case offline, unexpected
}

final class Sandbox: Sendable {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)

    func client(
        key: String = "app", proof: BackendProof? = nil, transport: @escaping Transport
    ) throws -> PushboyClient {
        try PushboyClient(
            publicAppKey: key, providerConfigId: route, storageDirectory: directory,
            proof: proof, transport: transport
        )
    }

    func client(clock: ManualClock, proof: BackendProof? = nil, transport: @escaping Transport) throws -> PushboyClient {
        try PushboyClient(
            publicAppKey: "app", providerConfigId: route, storageDirectory: directory,
            sleep: clock.sleep, wakeUps: clock.observe, supports: { _ in true }, proof: proof, transport: transport
        )
    }

    func client(restoring name: String, transport: @escaping Transport) throws -> PushboyClient {
        _ = try client(transport: transport)
        let file = try #require(Bundle.module.url(forResource: "states", withExtension: "json", subdirectory: "Fixtures"))
        let states = try JSONSerialization.jsonObject(with: Data(contentsOf: file)) as? [String: Any]
        try JSONSerialization.data(withJSONObject: #require(states?[name])).write(to: stateFile())
        return try client(proof: { _ in "mock-proof" }, transport: transport)
    }

    func stateFile() throws -> URL {
        let folder = directory.appendingPathComponent("Pushboy")
        let files = try FileManager.default.contentsOfDirectory(at: folder, includingPropertiesForKeys: nil)
        return try #require(files.first { $0.pathExtension == "json" })
    }

    deinit {
        try? FileManager.default.removeItem(at: directory)
    }
}

extension Request {
    func installed(_ uid: UUID = anonymous, version: Int64 = 1) -> Response {
        .installation(Installation(id: installationId, uid: uid, ownershipVersion: version))
    }

    func registered(_ id: UUID = UUID()) -> Response {
        .registration(Registration(
            id: id, providerConfigId: route, provider: "apns",
            registrationVersion: (expectedRegistrationVersion ?? -1) + 1, valid: true
        ))
    }
}

actor Recorder {
    private(set) var requests: [Request] = []
    var operations: [InstallationOperation] { requests.map(\.operation) }

    func record(_ request: Request) {
        requests.append(request)
    }
}

actor Gate {
    private var isOpen = false
    private var paused: [CheckedContinuation<Void, Never>] = []
    private var waiting: CheckedContinuation<Void, Never>?

    nonisolated func sync(_ client: PushboyClient) -> Task<Void, Error> {
        Task {
            defer { Task { await release() } }
            try await client.sync()
        }
    }

    func pause() async {
        guard !isOpen else { return }
        await wait {
            paused.append($0)
            waiting?.resume()
            waiting = nil
        }
    }

    func waitUntilPaused() async {
        guard !isOpen, paused.isEmpty else { return }
        await wait { waiting = $0 }
    }

    private func wait(_ start: (CheckedContinuation<Void, Never>) -> Void) async {
        let limit = Task {
            try await Task.sleep(nanoseconds: 5_000_000_000)
            Issue.record("Nobody came to the gate or opened it within 5 seconds")
            release()
        }
        defer { limit.cancel() }
        await withCheckedContinuation(start)
    }

    func release() {
        isOpen = true
        for continuation in paused { continuation.resume() }
        waiting?.resume()
        (paused, waiting) = ([], nil)
    }
}

final class ManualClock: @unchecked Sendable {
    private let lock = NSLock()
    private var sleepers: [UUID: (seconds: Double, wake: CheckedContinuation<Void, Error>)] = [:]
    private var wake: (@Sendable () -> Void)?
    private var isDeaf = false

    var alarms: [Double] { lock.withLock { sleepers.values.map(\.seconds) } }
    var isObserved: Bool { lock.withLock { wake != nil } }

    var ignoresCancellation: Bool {
        get { lock.withLock { isDeaf } }
        set { lock.withLock { isDeaf = newValue } }
    }

    @Sendable func sleep(_ seconds: Double) async throws {
        let id = UUID()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (wake: CheckedContinuation<Void, Error>) in
                lock.withLock {
                    if Task.isCancelled {
                        wake.resume(throwing: CancellationError())
                    } else {
                        sleepers[id] = (seconds, wake)
                    }
                }
            }
        } onCancel: {
            let sleeper = lock.withLock { isDeaf ? nil : sleepers.removeValue(forKey: id) }
            sleeper?.wake.resume(throwing: CancellationError())
        }
    }

    @Sendable func observe(_ wake: @escaping @Sendable () -> Void) -> any Sendable {
        lock.withLock { self.wake = wake }
        return self
    }

    func wakeUp() {
        lock.withLock { wake }?()
    }

    @discardableResult
    func wakeSleepers(where isDue: (_ seconds: Double) -> Bool) -> Bool {
        let due = lock.withLock {
            sleepers.filter { isDue($0.value.seconds) }.keys.compactMap { sleepers.removeValue(forKey: $0)?.wake }
        }
        for sleeper in due { sleeper.resume() }
        return !due.isEmpty
    }

    func skip(_ seconds: Double) async throws {
        try await eventually("Nobody sleeps for \(seconds) seconds") { wakeSleepers { $0 == seconds } }
    }

    func tick(_ seconds: Int) async throws {
        for _ in 1...seconds { try await skip(1) }
    }
}

func eventually(
    _ expectation: Comment = "Nothing changed", at location: SourceLocation = #_sourceLocation,
    _ condition: () async throws -> Bool
) async throws {
    for _ in 1...2_000 {
        if try await condition() { return }
        try await Task.sleep(nanoseconds: 1_000_000)
    }
    try #require(await condition(), expectation, sourceLocation: location)
}

final class Log<Entry: Sendable>: @unchecked Sendable {
    private let lock = NSLock()
    private var entries: [Entry] = []

    var all: [Entry] { lock.withLock { entries } }

    @Sendable func add(_ entry: Entry) {
        lock.withLock { entries.append(entry) }
    }
}

struct Weak<Object: AnyObject> {
    weak var object: Object?
}
