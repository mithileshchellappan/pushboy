actor Synchronizer {
    private let publicAppKey: String
    private let store: InstallationStore
    private let transport: Transport
    private var running: Task<Void, Error>?

    init(publicAppKey: String, store: InstallationStore, transport: @escaping Transport) {
        self.publicAppKey = publicAppKey
        self.store = store
        self.transport = transport
    }

    func sync() async throws {
        if let running { return try await running.value }
        let task = Task {
            defer { running = nil }
            try await drain()
        }
        running = task
        try await task.value
    }

    private func drain() async throws {
        while let request = store.read({ $0.nextRequest(publicAppKey: publicAppKey) }) {
            let response: Response
            do {
                response = try await transport(request)
            } catch {
                guard store.isPending(request) else { continue }
                throw error
            }
            switch try store.resolve(request, { try $0.apply(response, to: request) }) {
            case .failed(let error): throw error
            case .settled, nil: break
            }
        }
        if store.read(\.revocation) == .byServer { throw PushboyError.revoked }
    }
}
