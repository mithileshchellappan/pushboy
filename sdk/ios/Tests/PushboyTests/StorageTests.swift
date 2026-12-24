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

@Test(arguments: [("enrolling", [InstallationOperation.enroll]), ("enrolled", []), ("revoking", [.revoke])])
func stateSavedByAnEarlierVersionIsResumed(name: String, unsent: [InstallationOperation]) async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let transport: Transport = { request in
        await history.record(request)
        return request.operation == .enroll ? request.installed() : .accepted
    }
    _ = try sandbox.client(transport: transport)
    let fixture = try #require(Bundle.module.url(forResource: "states", withExtension: "json", subdirectory: "Fixtures"))
    let states = try JSONSerialization.jsonObject(with: Data(contentsOf: fixture)) as? [String: Any]
    try JSONSerialization.data(withJSONObject: #require(states?[name])).write(to: sandbox.stateFile())

    let client = try sandbox.client(transport: transport)
    #expect(client.installationId.uuidString == "DDDD0000-0000-4000-8000-000000000001")
    #expect(client.owner?.ownershipVersion == (name == "enrolled" ? 2 : nil))
    #expect(client.isRevoked == (name == "revoking"))
    try await client.sync()
    #expect(await history.operations == unsent)
    #expect(await history.requests.allSatisfy { $0.operationId.uuidString == "11110000-0000-4000-8000-000000000001" })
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
    let transport: Transport = { _ in throw Failure.unexpected }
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
    _ = try PushboyClient(publicAppKey: "app") { _ in throw Failure.unexpected }
    #expect(try FileManager.default.contentsOfDirectory(atPath: folder.path) == ["617070.json"])
    #expect(try folder.resourceValues(forKeys: [.isExcludedFromBackupKey]).isExcludedFromBackup == true)
}
#endif
