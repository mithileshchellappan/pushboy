import Foundation
import Pushboy
import Testing

let route = UUID(uuidString: "aaaa0000-0000-4000-8000-000000000001")!
let anonymous = UUID(uuidString: "bbbb0000-0000-4000-8000-000000000001")!
let account = UUID(uuidString: "cccc0000-0000-4000-8000-000000000001")!

enum Failure: Error {
    case offline, unexpected
}

final class Sandbox {
    let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)

    func client(
        key: String = "app", proof: BackendProof? = nil, transport: @escaping Transport
    ) throws -> Pushboy {
        try Pushboy(
            publicAppKey: key, providerConfigId: route, storageDirectory: directory,
            proof: proof, transport: transport
        )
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

actor Recorder {
    private(set) var requests: [Request] = []

    func record(_ request: Request) {
        requests.append(request)
    }
}

actor Gate {
    private var resume: CheckedContinuation<Void, Never>?
    private var waiting: CheckedContinuation<Void, Never>?

    func pause() async {
        await withCheckedContinuation {
            resume = $0
            waiting?.resume()
        }
    }

    func waitUntilPaused() async {
        if resume == nil {
            await withCheckedContinuation { waiting = $0 }
        }
    }

    func release() {
        resume?.resume()
    }
}
