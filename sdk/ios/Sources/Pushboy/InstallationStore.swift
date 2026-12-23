import Foundation
#if canImport(Darwin)
import Darwin
#else
import Glibc
#endif

final class InstallationStore {
    private let file: URL
    private let lock: Int32

    init(publicAppKey: String, directory: URL?) throws {
        let manager = FileManager.default
        let root = try directory ?? manager.url(
            for: .applicationSupportDirectory, in: .userDomainMask, appropriateFor: nil, create: true
        )
        var folder = root.appendingPathComponent("Pushboy", isDirectory: true)
        try manager.createDirectory(at: folder, withIntermediateDirectories: true)
        #if os(iOS)
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        try folder.setResourceValues(values)
        #endif

        let name = publicAppKey.utf8.map { String(format: "%02x", $0) }.joined()
        file = folder.appendingPathComponent(name + ".json")
        let descriptor = open(folder.appendingPathComponent(name + ".lock").path, O_CREAT | O_RDWR, 0o600)
        guard descriptor >= 0 else { throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO) }
        guard flock(descriptor, LOCK_EX | LOCK_NB) == 0 else {
            close(descriptor)
            throw PushboyError.installationInUse
        }
        lock = descriptor
    }

    deinit {
        close(lock)
    }

    func load() throws -> InstallationState {
        do {
            return try JSONDecoder().decode(InstallationState.self, from: Data(contentsOf: file))
        } catch CocoaError.fileReadNoSuchFile {
            let state = InstallationState()
            try save(state)
            return state
        }
    }

    func save(_ state: InstallationState) throws {
        let data = try JSONEncoder().encode(state)
        #if os(iOS)
        try data.write(to: file, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        #else
        try data.write(to: file, options: .atomic)
        #endif
    }
}
