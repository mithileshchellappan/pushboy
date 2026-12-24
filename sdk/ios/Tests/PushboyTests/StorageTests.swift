import Foundation
import Pushboy
import Testing

@Test func unreadableStateIsKeptAndUndecodableStateStartsANewInstallation() throws {
    let sandbox = Sandbox()
    func open() throws -> PushboyClient { try sandbox.client { request, _ in request.installed() } }
    let original = try open().installationId
    let file = try sandbox.stateFile()
    try FileManager.default.setAttributes([.posixPermissions: 0], ofItemAtPath: file.path)
    #expect(throws: CocoaError.self) { _ = try open() }
    try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: file.path)
    #expect(try open().installationId == original)

    try Data("{".utf8).write(to: file)
    let replacement = try open().installationId
    #expect(replacement != original)
    #expect(try open().installationId == replacement)
}

@Test(arguments: [
    ("enrolling", [InstallationOperation.enroll]), ("enrolled", []), ("revoking", [.revoke]),
    ("signingIn", [.identify(namespace: "store", externalId: "customer")]),
    ("signedIn", [.membership(.publicTopic("news"), subscribed: true), .membership(.privateTopic("orders"), subscribed: false)]),
    ("signingOut", [.refresh, .logout])
])
func stateSavedByAnEarlierVersionIsResumed(name: String, unsent: [InstallationOperation]) async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client(restoring: name) { request, _ in
        await history.record(request)
        switch request.operation {
        case .membership, .revoke: return .accepted
        case .identify, .logout: return request.installed(account, version: 2)
        case .enroll, .refresh: return request.installed()
        default: throw Failure.unexpected
        }
    }
    #expect(client.installationId.uuidString == "DDDD0000-0000-4000-8000-000000000001")
    #expect(client.owner?.ownershipVersion == ["enrolled": 2, "signedIn": 2][name])
    #expect(client.isRevoked == (name == "revoking"))
    #expect(client.isIdentified == (name == "signedIn"))
    try await client.sync()
    #expect(await history.operations == unsent)
    #expect(await history.requests.allSatisfy { $0.operationId.uuidString.hasPrefix("11110000") })
}

@Test func tokenWorkSavedByAnEarlierVersionIsResumed() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let client = try sandbox.client(restoring: "changingToken") { request, _ in
        await history.record(request)
        switch request.operation {
        case .permission: return request.installed(version: 2)
        case .invalidateRegistration: return .accepted
        default: return request.registered()
        }
    }
    #expect(client.registration?.registrationVersion == 3)
    #expect(client.notificationPermission == .authorized)
    try await client.sync()
    let operations = await history.operations
    try #require(operations.count == 4)
    guard case .register(let endpoint) = operations[1], case .claim(endpoint, let source) = operations[2] else {
        throw Failure.unexpected
    }
    #expect(operations[0] == .permission(.denied))
    #expect(endpoint.token == "00abff")
    #expect(source.registrationVersion == 5)
    #expect(operations[3] == .invalidateRegistration)
}

@Test func loginSentByAnEarlierVersionIsStillUndone() throws {
    let sandbox = Sandbox()
    let client = try sandbox.client(restoring: "signingIn") { _, _ in throw Failure.unexpected }
    try client.logout()
    #expect(client.pendingCount == 2)
}

@Test func changeThatCannotBeSavedHasNoEffect() throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { _, _ in throw Failure.unexpected }
    let folder = try sandbox.stateFile().deletingLastPathComponent().path
    try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: folder)
    #expect(throws: CocoaError.self) { try client.revoke() }
    try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: folder)
    #expect(!client.isRevoked)
}

@Test func oneClientOwnsAnInstallationAtATime() throws {
    let sandbox = Sandbox()
    let transport: Transport = { _, _ in throw Failure.unexpected }
    var client: PushboyClient? = try sandbox.client(transport: transport)
    let id = client?.installationId
    let link = Sandbox()
    try FileManager.default.createSymbolicLink(at: link.directory, withDestinationURL: sandbox.directory)
    for other in [sandbox, link] {
        #expect(throws: PushboyError.installationInUse) { _ = try other.client(transport: transport) }
    }
    client = nil
    #expect(try sandbox.client(transport: transport).installationId == id)
}

@Test func appKeysAreCheckedAndTheLongestOneFits() throws {
    let sandbox = Sandbox()
    let transport: Transport = { _, _ in throw Failure.unexpected }
    let longest = String(repeating: "x", count: 120)
    for key in ["", " ", "a\0", longest + "x", String(repeating: "é", count: 61)] {
        #expect(throws: PushboyError.invalidInput) { _ = try sandbox.client(key: key, transport: transport) }
    }
    _ = try sandbox.client(key: longest, transport: transport)
}

#if os(iOS)
@Test func stateIsKeptInApplicationSupportWithoutBackup() throws {
    let support = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
    let folder = support.appendingPathComponent("Pushboy")
    defer { try? FileManager.default.removeItem(at: folder) }
    _ = try PushboyClient(publicAppKey: "app", providerConfigId: route) { _, _ in throw Failure.unexpected }
    #expect(try FileManager.default.contentsOfDirectory(atPath: folder.path) == ["617070.json"])
    #expect(try folder.resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup == true)
}
#endif
