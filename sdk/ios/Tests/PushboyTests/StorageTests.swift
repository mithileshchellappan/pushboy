import Foundation
import Pushboy
import Testing

@Test func unreadableStateIsKeptAndUndecodableStateStartsANewInstallation() throws {
    let sandbox = Sandbox()
    func open() throws -> PushboyClient { try sandbox.client { $0.installed() } }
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

@Test func changeThatCannotBeSavedHasNoEffect() throws {
    let sandbox = Sandbox()
    let client = try sandbox.client { _ in throw Failure.unexpected }
    let folder = try sandbox.stateFile().deletingLastPathComponent().path
    try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: folder)
    #expect(throws: CocoaError.self) { try client.revoke() }
    try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: folder)
    #expect(!client.isRevoked)
}

@Test func oneClientOwnsAnInstallationAtATime() throws {
    let sandbox = Sandbox()
    let transport: Transport = { _ in throw Failure.unexpected }
    var client: PushboyClient? = try sandbox.client(transport: transport)
    let id = client?.installationId
    #expect(throws: PushboyError.installationInUse) { _ = try sandbox.client(transport: transport) }
    client = nil
    #expect(try sandbox.client(transport: transport).installationId == id)
}

@Test func installationStaysInUseWhileAReleasedClientIsStillSyncing() async throws {
    let sandbox = Sandbox()
    let gate = Gate()
    let sync = try gate.sync(sandbox.client { request in
        await gate.pause()
        return request.installed()
    })
    await gate.waitUntilPaused()
    #expect(throws: PushboyError.installationInUse) { _ = try sandbox.client { $0.installed() } }
    await gate.release()
    try await sync.value
}

@Test func appKeysAreCheckedAndTheLongestOneFits() throws {
    let sandbox = Sandbox()
    let transport: Transport = { _ in throw Failure.unexpected }
    let longest = String(repeating: "x", count: 120)
    for key in ["", " ", "a\0", longest + "x"] {
        #expect(throws: PushboyError.invalidInput) { _ = try sandbox.client(key: key, transport: transport) }
    }
    _ = try sandbox.client(key: longest, transport: transport)
}

#if os(iOS)
@Test func installationIsExcludedFromBackup() throws {
    let sandbox = Sandbox()
    _ = try sandbox.client { _ in throw Failure.unexpected }
    let folder = try sandbox.stateFile().deletingLastPathComponent()
    #expect(try folder.resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup == true)
}
#endif
