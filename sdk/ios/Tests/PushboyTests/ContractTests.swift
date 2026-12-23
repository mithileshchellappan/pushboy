import Foundation
import Pushboy
import Testing

private struct Exchange<Result: Decodable & Sendable>: Decodable, Sendable {
    struct Body: Decodable {
        struct Identity: Decodable {
            let namespace: String
            let externalId: String
        }

        let operationId: UUID?
        let expectedOwnershipVersion: Int64?
        let identity: Identity?
        let providerConfigId: UUID?
        let token: String?
        let expectedRegistrationId: UUID?
        let expectedRegistrationVersion: Int64?
        let source: ClaimSource?
    }

    let request: Body
    let response: Result

    func check(_ actual: Request) {
        #expect((request.operationId == nil) == (actual.operation == .enroll))
        #expect(actual.expectedOwnershipVersion == request.expectedOwnershipVersion)
        #expect(actual.expectedRegistrationId == request.expectedRegistrationId)
        #expect(actual.expectedRegistrationVersion == request.expectedRegistrationVersion)
        switch actual.operation {
        case .identify(let namespace, let externalId):
            #expect(namespace == request.identity?.namespace)
            #expect(externalId == request.identity?.externalId)
        case .register(let endpoint), .claim(let endpoint, _):
            #expect(endpoint.providerConfigId == request.providerConfigId)
            #expect(endpoint.token == request.token)
            if case .claim(_, let source) = actual.operation {
                #expect(source == request.source)
            }
        default: break
        }
    }
}

private struct Reinstall: Decodable {
    struct Bound: Decodable {
        let source: ClaimSource
    }

    let enrollInstallation: Exchange<Installation>
    let identifyInstallation: Exchange<Installation>
    let registerInstallationPush: Exchange<Bound>
    let claimInstallationPush: Exchange<Registration>
    let logoutInstallation: Exchange<Installation>

    func ownerResponse(_ exchange: Exchange<Installation>, for request: Request) -> Response {
        exchange.check(request)
        let result = exchange.response
        #expect(result.id == enrollInstallation.response.id)
        return request.installed(result.uid, version: result.ownershipVersion)
    }
}

@Test func reinstallClaimsOnlyTheExactCollisionAndRetriesWithTheSameSource() async throws {
    let url = try #require(Bundle.module.url(forResource: "reinstall", withExtension: "json", subdirectory: "Fixtures"))
    let fixture = try JSONDecoder().decode(Reinstall.self, from: Data(contentsOf: url))
    let sandbox = Sandbox()
    let history = Recorder()
    let original = try sandbox.client { request, _ in request.installed() }
    let oldId = original.installationId
    try await original.sync()
    let fresh = Sandbox()
    do {
        let client = try fresh.client(proof: { _ in "mock-proof" }) { request, _ in
            await history.record(request)
            switch request.operation {
            case .enroll: return fixture.ownerResponse(fixture.enrollInstallation, for: request)
            case .identify: return fixture.ownerResponse(fixture.identifyInstallation, for: request)
            case .register:
                fixture.registerInstallationPush.check(request)
                return .bound(fixture.registerInstallationPush.response.source)
            case .claim:
                fixture.claimInstallationPush.check(request)
                throw Failure.offline
            default: throw Failure.unexpected
            }
        }
        #expect(client.installationId != oldId)
        try await client.identify(namespace: "store", externalId: "customer")
        try await client.didRegisterForRemoteNotifications(deviceToken: Data([0, 171, 255]))
        await #expect(throws: Failure.offline) { try await client.sync() }
        #expect(await client.owner?.uid == account)
    }
    let resumed = try fresh.client { request, _ in
        switch request.operation {
        case .claim:
            #expect(await history.requests.last == request)
            return .registration(fixture.claimInstallationPush.response)
        case .logout:
            await history.record(request)
            return fixture.ownerResponse(fixture.logoutInstallation, for: request)
        default: throw Failure.unexpected
        }
    }
    try await resumed.sync()
    #expect(await resumed.owner?.uid == account)
    #expect(await resumed.registration?.registrationVersion == 1)
    try await resumed.logout()
    try await resumed.sync()
    #expect(await resumed.owner?.uid == fixture.logoutInstallation.response.uid)
    #expect(await original.owner?.uid == anonymous)
    #expect(await Set(history.requests.map(\.operationId)).count == 5)
}
