#if os(iOS) || os(macOS)
import CryptoKit
import Foundation

extension PushboyClient {
    /// Opens the saved state of this installation, or creates it at the first launch, and connects it to your Pushboy
    /// server. Nothing is sent yet.
    ///
    /// Create one client per app key at launch and keep it for as long as the app runs. A client that is released
    /// stops. ``syncAutomatically(onError:)`` or ``sync()`` enrolls the phone and sends its token. The secret of the
    /// installation is kept in the Keychain.
    ///
    /// Phones cannot make other changes on the server yet. The methods for accounts, topics, notification permission,
    /// turning push off and revocation throw an error, usually ``PushboyError/unsupported``.
    ///
    /// - Parameters:
    ///   - publicAppKey: The public key that Pushboy returned when phone access was enabled. Never put a server key in
    ///     an app.
    ///   - providerConfigId: The ID of your app's APNs provider route in Pushboy.
    ///   - apiURL: The address of your Pushboy server. It has to use HTTPS, except on `localhost`.
    ///   - storageDirectory: The folder for the saved state, or `nil` for Application Support. Do not share it with an
    ///     app extension.
    /// - Throws: ``PushboyError/installationInUse`` while another client uses the same app key,
    ///   ``PushboyError/invalidInput`` if the address does not use HTTPS or the key is blank or longer than 120 bytes,
    ///   or a file error, for example while the phone has not been unlocked since a restart.
    public convenience init(
        publicAppKey: String, providerConfigId: UUID, apiURL: URL, storageDirectory: URL? = nil
    ) throws {
        switch (apiURL.scheme?.lowercased(), apiURL.host) {
        case ("https", _?), ("http", "localhost"), ("http", "127.0.0.1"), ("http", "::1"): break
        default: throw PushboyError.invalidInput
        }
        let keychain = Keychain(service: "\(Bundle.main.bundleIdentifier ?? "").pushboy.\(publicAppKey)")
        let api = MobileAPI(url: apiURL, session: URLSession(configuration: .ephemeral), credentials: keychain)
        try self.init(
            publicAppKey: publicAppKey, providerConfigId: providerConfigId, storageDirectory: storageDirectory,
            supports: MobileAPI.supports, proof: nil, transport: api.respond
        )
    }
}

struct MobileAPI: Sendable {
    let url: URL
    let session: URLSession
    let credentials: any CredentialStore

    static func supports(_ operation: InstallationOperation) -> Bool {
        operation.route != nil
    }

    @Sendable func respond(to request: Request, proof: String?) async throws -> Response {
        let saved = try credentials.read()
        let current = saved.first { $0.installationId == request.installationId }
        guard let secret = try current?.secret ?? newSecret(for: request) else { return .revoked }
        guard case .claim = request.operation else { return try await send(request, secret) }
        let previous = saved.filter { $0.installationId != request.installationId }.sorted { $0.created > $1.created }
        for source in previous.prefix(10) {
            let response = try await send(request, secret, source: source.secret)
            if case .rejected = response { continue }
            return response
        }
        return .rejected
    }

    private func newSecret(for request: Request) throws -> String? {
        guard request.operation == .enroll else { return nil }
        let secret = SymmetricKey(size: .bits256).withUnsafeBytes { Data($0) }.base64EncodedString()
            .replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_")
            .replacingOccurrences(of: "=", with: "")
        try credentials.add(secret, for: request.installationId)
        return secret
    }

    private func send(_ request: Request, _ secret: String, source: String? = nil) async throws -> Response {
        guard let route = request.operation.route else { throw PushboyError.unsupported }
        return try await answer {
            guard request.operation.changesRegistration else {
                return .installation(try await load(route, request, secret))
            }
            return .registration(try await load(route, request, secret, source: source))
        } onConflict: {
            .registrationConflict(current: try await load(("GET", "/push-registration"), request, secret))
        }
    }

    private func answer(
        _ call: () async throws -> Response, onConflict readCurrent: () async throws -> Response
    ) async throws -> Response {
        do { return try await call() } catch let refusal as Refusal {
            switch (refusal.code, refusal.source) {
            case ("rejected", _), ("provider_not_found", _): return .rejected
            case ("installation_gone", _): return .revoked
            case ("token_held", let source?): return .bound(source)
            case ("registration_conflict", _):
                return try await answer(readCurrent, onConflict: { throw PushboyError.invalidResponse })
            case ("registration_missing", _): return .registrationConflict(current: nil)
            case ("retry", _): throw PushboyError.unavailable
            default: throw PushboyError.invalidResponse
            }
        }
    }

    private func load<Reply: Decodable>(
        _ route: Route, _ request: Request, _ secret: String, source: String? = nil
    ) async throws -> Reply {
        let path = "v1/mobile/devices/\(request.installationId)\(route.path)"
        var call = URLRequest(url: url.appendingPathComponent(path))
        call.httpMethod = route.method
        call.setValue(request.publicAppKey, forHTTPHeaderField: "X-Pushboy-App-Key")
        call.setValue("Bearer \(secret)", forHTTPHeaderField: "Authorization")
        call.setValue(source, forHTTPHeaderField: "X-Pushboy-Source-Credential")
        if route.method != "GET" {
            call.setValue("application/json", forHTTPHeaderField: "Content-Type")
            call.httpBody = try JSONEncoder().encode(Change(request))
        }
        let (body, response) = try await session.data(for: call, delegate: NoRedirects())
        if let reply = try? JSONDecoder().decode(Reply.self, from: body) { return reply }
        if let refusal = try? JSONDecoder().decode(Refusal.self, from: body) { throw refusal }
        let status = (response as? HTTPURLResponse)?.statusCode ?? 0
        throw status == 429 || status >= 500 ? PushboyError.unavailable : PushboyError.invalidResponse
    }
}

private typealias Route = (method: String, path: String)

private extension InstallationOperation {
    var route: Route? {
        switch self {
        case .enroll: ("PUT", "")
        case .refresh: ("GET", "")
        case .register: ("PUT", "/push-registration")
        case .claim: ("POST", "/push-registration/claim")
        case .permission, .identify, .logout, .invalidateRegistration, .membership, .revoke: nil
        }
    }
}

private struct Change: Encodable {
    let operationId: UUID
    let os: String?
    let providerConfigId: UUID?
    let token: String?
    let expectedRegistrationId: UUID?
    let expectedRegistrationVersion: Int64?
    let expectedOwnershipVersion: Int64?
    let source: ClaimSource?

    init(_ request: Request) {
        operationId = request.operationId
        os = request.operation == .enroll ? "ios" : nil
        providerConfigId = request.operation.endpoint?.providerConfigId
        token = request.operation.endpoint?.token
        expectedRegistrationId = request.expectedRegistrationId
        expectedRegistrationVersion = request.expectedRegistrationVersion
        expectedOwnershipVersion = request.expectedOwnershipVersion
        source = if case .claim(_, let source) = request.operation { source } else { nil }
    }
}

private struct Refusal: Decodable, Error {
    let code: String
    let source: ClaimSource?
}

private final class NoRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(
        _ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
        newRequest request: URLRequest
    ) async -> URLRequest? { nil }
}
#endif
