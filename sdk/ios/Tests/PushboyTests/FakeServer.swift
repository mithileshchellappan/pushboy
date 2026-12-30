#if os(iOS) || os(macOS)
import Foundation
@testable import Pushboy

final class FakeServer: URLProtocol {
    typealias Answer = @Sendable (URLRequest) async throws -> (status: Int, body: Data)
    private struct Call: @unchecked Sendable { let server: FakeServer }

    static let session: URLSession = {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [FakeServer.self]
        return URLSession(configuration: configuration)
    }()
    private static let lock = NSLock()
    nonisolated(unsafe) private static var servers: [String: AsyncStream<Call>.Continuation] = [:]
    private var answering: Task<Void, Never>?

    static func start(_ answer: @escaping Answer) -> URL {
        let host = UUID().uuidString.lowercased()
        let (calls, server) = AsyncStream<Call>.makeStream()
        lock.withLock { servers[host] = server }
        Task {
            for await call in calls {
                let answering = Task { await call.server.finish(answer) }
                lock.withLock { call.server.answering = answering }
                await answering.value
            }
        }
        return URL(string: "https://\(host)/push")!
    }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        let server = Self.lock.withLock { Self.servers[request.url?.host ?? ""] }
        server?.yield(Call(server: self))
    }

    override func stopLoading() {
        Self.lock.withLock { answering }?.cancel()
    }

    private func finish(_ answer: Answer) async {
        var call = request
        call.httpBody = call.httpBodyStream.map(Self.read)
        do {
            let (status, body) = try await answer(call)
            let target = (300...399).contains(status) ? String(decoding: body, as: UTF8.self) : nil
            let headers = target.map { ["Location": $0] }
            let response = HTTPURLResponse(url: call.url!, statusCode: status, httpVersion: nil, headerFields: headers)!
            if let target {
                call.url = URL(string: target)
                client?.urlProtocol(self, wasRedirectedTo: call, redirectResponse: response)
            }
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: body)
            client?.urlProtocolDidFinishLoading(self)
        } catch {
            client?.urlProtocol(self, didFailWithError: error)
        }
    }

    private static func read(_ stream: InputStream) -> Data {
        var body = Data(), buffer = [UInt8](repeating: 0, count: 4096)
        stream.open()
        defer { stream.close() }
        while case let count = stream.read(&buffer, maxLength: buffer.count), count > 0 { body.append(contentsOf: buffer[..<count]) }
        return body
    }
}

final class SavedCredentials: CredentialStore, @unchecked Sendable {
    private let lock = NSLock()
    private var saved: [Credential] = []

    func read() -> [Credential] {
        lock.withLock { saved }
    }

    func add(_ secret: String, for installationId: UUID) {
        lock.withLock {
            let created = Date(timeIntervalSinceReferenceDate: Double(saved.count))
            saved.append(Credential(installationId: installationId, secret: secret, created: created))
        }
    }
}

extension Sandbox {
    func phone(
        of server: URL, _ credentials: any CredentialStore = SavedCredentials(),
        sleep: @escaping Sleep = { try await Task.sleep(nanoseconds: UInt64($0 * 1_000_000_000)) }
    ) throws -> PushboyClient {
        let api = MobileAPI(url: server, session: FakeServer.session, credentials: credentials)
        return try PushboyClient(
            publicAppKey: "app", providerConfigId: route, storageDirectory: directory, sleep: sleep,
            supports: MobileAPI.supports, proof: nil, transport: api.respond
        )
    }
}
#endif
