import Foundation
import Pushboy
import Testing

let anonymous = UUID(uuidString: "bbbb0000-0000-4000-8000-000000000001")!

enum Failure: Error {
    case offline, unexpected
}

final class Sandbox: Sendable {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)

    func client(key: String = "app", transport: @escaping Transport) throws -> PushboyClient {
        try PushboyClient(publicAppKey: key, storageDirectory: directory, transport: transport)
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
    func installed() -> Response {
        .installation(Installation(id: installationId, uid: anonymous, ownershipVersion: 1))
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
        await withCheckedContinuation {
            paused.append($0)
            waiting?.resume()
            waiting = nil
        }
    }

    func waitUntilPaused() async {
        guard !isOpen, paused.isEmpty else { return }
        await withCheckedContinuation { waiting = $0 }
    }

    func release() {
        isOpen = true
        for continuation in paused { continuation.resume() }
        waiting?.resume()
        (paused, waiting) = ([], nil)
    }
}
