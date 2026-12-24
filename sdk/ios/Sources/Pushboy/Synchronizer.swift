actor Synchronizer {
    private let publicAppKey: String
    private let store: InstallationStore
    private let proof: BackendProof?
    private let transport: Transport
    private var running: Task<Void, Error>?

    init(publicAppKey: String, store: InstallationStore, proof: BackendProof?, transport: @escaping Transport) {
        self.publicAppKey = publicAppKey
        self.store = store
        self.proof = proof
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
        var retried: [InstallationOperation] = []
        while let request = try store.update({ $0.nextRequest(publicAppKey: publicAppKey) }) {
            let response: Response
            do {
                response = try await send(request)
            } catch {
                guard store.isPending(request) else { continue }
                throw error
            }
            switch try store.resolve(request, { try $0.apply(response, to: request) }) {
            case .failed(let error): throw error
            case .retrying(let operation, let error):
                if retried.contains(operation) { throw error }
                retried.append(operation)
            case .settled, nil: break
            }
        }
    }

    private func send(_ request: Request) async throws -> Response {
        var authorization: String?
        if request.operation.requiresProof {
            guard let proof else { throw PushboyError.proofRequired }
            authorization = try await proof(request)
            guard authorization?.isNonBlank == true else { return .rejected }
        }
        guard try store.resolve(request, { $0.loginSent = request.operation.isIdentify }) != nil else {
            throw CancellationError()
        }
        return try await transport(request, authorization)
    }
}
