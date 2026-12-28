typealias Sleep = @Sendable (_ seconds: Double) async throws -> Void
typealias WakeUps = @Sendable (_ wake: @escaping @Sendable () -> Void) -> any Sendable

actor Synchronizer {
    private let publicAppKey: String
    private let store: InstallationStore
    private let sleep: Sleep
    private let wakeUps: WakeUps
    private let proof: BackendProof?
    private let transport: Transport
    private var running: Task<Void, Error>?
    private var sending: (request: Request, response: Task<Response, Error>)?
    private var onError: (@Sendable (any Error) -> Void)?
    private var observer: (any Sendable)?
    private var retry: Task<Void, Error>?
    private var pause = 0.0
    private var calls = 0

    init(
        publicAppKey: String, store: InstallationStore, sleep: @escaping Sleep, wakeUps: @escaping WakeUps,
        proof: BackendProof?, transport: @escaping Transport
    ) {
        self.publicAppKey = publicAppKey
        self.store = store
        self.sleep = sleep
        self.wakeUps = wakeUps
        self.proof = proof
        self.transport = transport
    }

    deinit {
        retry?.cancel()
    }

    func syncAutomatically(onError: @escaping @Sendable (any Error) -> Void) {
        self.onError = onError
        observer = wakeUps { [weak self] in Task { await self?.wake() } }
        wake()
    }

    func wake() {
        guard onError != nil else { return }
        pause = 0
        Task { try? await sync() }
    }

    func sync() async throws {
        if let sending, isOvertaken(sending.request) { sending.response.cancel() }
        if let running { return try await running.value }
        retry?.cancel()
        let count = store.read(\.pending.count)
        let task = Task {
            defer { running = nil }
            do { try await drain() } catch {
                if let onError {
                    retryLater(hasProgressed: store.read(\.pending.count) < count)
                    onError(error)
                }
                throw error
            }
        }
        running = task
        try await task.value
    }

    private func retryLater(hasProgressed: Bool = false) {
        guard !store.read(\.pending.isEmpty) else { return }
        pause = hasProgressed ? 0 : min(max(pause * 2, 1), 300)
        retry = Task { [weak self, sleep, pause] in
            try await sleep(pause)
            try await self?.retryNow()
        }
    }

    private func retryNow() async throws {
        try Task.checkCancellation()
        guard calls == 0 else { return retryLater() }
        try await sync()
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
        calls += 1
        let call = Task { [weak self] in
            let answer: Result<Answer, Error>
            do { answer = .success(try await callback()) } catch { answer = .failure(error) }
            await self?.callEnded()
            stream.yield(with: answer)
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

    private func callEnded() {
        calls -= 1
    }
}
