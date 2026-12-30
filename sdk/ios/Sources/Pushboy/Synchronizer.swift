typealias Sleep = @Sendable (_ seconds: Double) async throws -> Void

actor Synchronizer {
    private let publicAppKey: String
    private let store: InstallationStore
    private let sleep: Sleep
    private let proof: BackendProof?
    private let transport: Transport
    private var running: Task<Void, Error>?
    private var sending: (request: Request, response: Task<Response, Error>)?

    init(
        publicAppKey: String, store: InstallationStore, sleep: @escaping Sleep,
        proof: BackendProof?, transport: @escaping Transport
    ) {
        self.publicAppKey = publicAppKey
        self.store = store
        self.sleep = sleep
        self.proof = proof
        self.transport = transport
    }

    func sync() async throws {
        if let sending, isOvertaken(sending.request) { sending.response.cancel() }
        if let running { return try await running.value }
        let task = Task {
            defer { running = nil }
            try await drain()
        }
        running = task
        try await task.value
    }

    private func drain(while isWanted: (InstallationOperation) -> Bool = { _ in true }) async throws {
        var hasRetried = false
        while let request = try store.update({ $0.nextRequest(publicAppKey: publicAppKey) }), isWanted(request.operation) {
            let sent = Task { try await send(request) }
            sending = (request, sent)
            let outcome: Outcome?
            do {
                let response = try await sent.value
                outcome = try store.resolve(request) { try $0.apply(response, to: request) }
            } catch {
                if sent.isCancelled || isOvertaken(request) { continue }
                throw error
            }
            switch outcome {
            case .failed(let error):
                if case .rejected = error { try? await drain(while: \.mustComplete) }
                throw error
            case .retrying(let error):
                if hasRetried { throw error }
                hasRetried = true
            case .settled, nil: break
            }
        }
        if store.read(\.revocation) == .byServer { throw PushboyError.revoked }
    }

    private func isOvertaken(_ request: Request) -> Bool {
        store.read { $0.isOvertaken(request) }
    }

    private func send(_ request: Request) async throws -> Response {
        var authorization: String?
        if request.operation.requiresProof {
            guard let proof else { throw PushboyError.proofRequired }
            authorization = try await withTimeLimit { try await proof(request) }
            guard authorization?.isNonBlank == true else { return .rejected }
        }
        guard try store.resolve(request, { $0.willSend(request) }) != nil else { throw CancellationError() }
        return try await withTimeLimit { [transport, authorization] in try await transport(request, authorization) }
    }

    private func withTimeLimit<Answer: Sendable>(
        _ callback: @escaping @Sendable () async throws -> Answer
    ) async throws -> Answer {
        try Task.checkCancellation()
        let (answers, stream) = AsyncThrowingStream<Answer, Error>.makeStream()
        let call = Task {
            do { stream.yield(try await callback()) } catch { stream.finish(throwing: error) }
        }
        let timer = Task { [sleep] in
            for _ in 1...30 { try await sleep(1) }
            stream.finish(throwing: PushboyError.timedOut)
        }
        defer {
            call.cancel()
            timer.cancel()
        }
        for try await answer in answers { return answer }
        throw CancellationError()
    }
}
