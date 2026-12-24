import Foundation
import Pushboy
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

    func registered(_ id: UUID = UUID(), valid: Bool = true) -> Response {
        .registration(Registration(
            id: id, providerConfigId: route, provider: "apns",
            registrationVersion: (expectedRegistrationVersion ?? -1) + 1, valid: valid
        ))
    }
}

extension Response {
    static func registrationConflict(_ id: UUID, version: Int64, valid: Bool) -> Response {
        .registrationConflict(current: Registration(
            id: id, providerConfigId: route, provider: "apns", registrationVersion: version, valid: valid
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

    func pause() async {
        guard !isOpen else { return }
        await withCheckedContinuation {
            paused.append($0)
            waiting?.resume()
            waiting = nil
        }
    }

    func waitUntilPaused() async {
        guard paused.isEmpty else { return }
        await withCheckedContinuation { waiting = $0 }
    }

    func release() {
        isOpen = true
        for continuation in paused { continuation.resume() }
        paused = []
    }
}
