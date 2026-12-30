import Foundation

final class InstallationStore: @unchecked Sendable {
    private let lock = NSLock()
    private let file: URL
    private var state: InstallationState
    private var hasClosed = false

    static func file(publicAppKey: String, directory: URL?) throws -> URL {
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
        return folder.resolvingSymlinksInPath().appendingPathComponent(name + ".json")
    }

    init(_ file: URL) throws {
        self.file = file
        do {
            state = try JSONDecoder().decode(InstallationState.self, from: Data(contentsOf: file))
            (state.confirmedPermission, state.confirmedEndpoint) = (nil, nil)
        } catch let error where error is DecodingError || (error as? CocoaError)?.code == .fileReadNoSuchFile {
            state = InstallationState()
            try save(state)
        }
    }

    func read<Value>(_ body: (InstallationState) throws -> Value) rethrows -> Value {
        try lock.withLock { try body(state) }
    }

    func update<Value>(_ change: (inout InstallationState) throws -> Value) throws -> Value {
        try lock.withLock {
            guard !hasClosed else { throw CancellationError() }
            var next = state
            let value = try change(&next)
            if next != state { try save(next) }
            state = next
            return value
        }
    }

    var isClosed: Bool { lock.withLock { hasClosed } }

    func close() {
        lock.withLock { hasClosed = true }
    }

    func resolve<Value>(_ request: Request, _ change: (inout InstallationState) throws -> Value) throws -> Value? {
        try update { state in
            guard state.pending.contains(where: { $0.id == request.operationId }) else { return nil }
            return try change(&state)
        }
    }

    private func save(_ state: InstallationState) throws {
        let data = try JSONEncoder().encode(state)
        #if os(iOS)
        try data.write(to: file, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        #else
        try data.write(to: file, options: .atomic)
        #endif
    }
}

final class FileClaim: Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var claimed: Set<URL> = []
    private let file: URL

    init(_ file: URL) throws {
        guard Self.lock.withLock({ Self.claimed.insert(file).inserted }) else { throw PushboyError.installationInUse }
        self.file = file
    }

    deinit {
        _ = Self.lock.withLock { Self.claimed.remove(file) }
    }
}
