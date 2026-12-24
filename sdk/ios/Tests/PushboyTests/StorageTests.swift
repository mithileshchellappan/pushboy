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

@Test func stateSavedByTheFirstReleaseResumesItsPendingWork() async throws {
    let sandbox = Sandbox()
    _ = try sandbox.client { _, _ in throw Failure.unexpected }
    let saved = try #require(Bundle.module.url(forResource: "state", withExtension: "json", subdirectory: "Fixtures"))
    try Data(contentsOf: saved).write(to: sandbox.stateFile())
    let history = Recorder()
    let client = try sandbox.client(proof: { _ in "mock-proof" }) { request, _ in
        await history.record(request)
        throw Failure.offline
    }
    #expect(client.installationId.uuidString == "DDDD0000-0000-4000-8000-000000000001")
    #expect(client.registration?.registrationVersion == 3)
    #expect(client.notificationPermission == .authorized)
    #expect(client.pendingCount == 11)
    await #expect(throws: Failure.offline) { try await client.sync() }
    let request = try #require(await history.requests.first)
    #expect(request.operationId.uuidString == "11110000-0000-4000-8000-000000000001")
    #expect(request.operation == .membership(.privateTopic("orders"), subscribed: true))
    #expect(request.owner == Installation(id: client.installationId, uid: account, ownershipVersion: 2))
}

@Test func oneClientOwnsAnInstallationAtATime() throws {
    let sandbox = Sandbox()
    let transport: Transport = { _, _ in throw Failure.unexpected }
    var client: PushboyClient? = try sandbox.client(transport: transport)
    let id = client?.installationId
    #expect(throws: PushboyError.installationInUse) { _ = try sandbox.client(transport: transport) }
    client = nil
    #expect(try sandbox.client(transport: transport).installationId == id)
}

#if os(iOS)
@Test func installationIsExcludedFromBackup() throws {
    let sandbox = Sandbox()
    _ = try sandbox.client { _, _ in throw Failure.unexpected }
    let folder = try sandbox.stateFile().deletingLastPathComponent()
    #expect(try folder.resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup == true)
}
#endif
