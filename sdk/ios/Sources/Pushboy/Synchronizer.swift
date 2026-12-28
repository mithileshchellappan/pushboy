import Foundation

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
    private var calls: [UUID: Request] = [:]
    private var errors: [any Error] = []
    private var onError: (@Sendable (any Error) -> Void)?
    private var observer: (any Sendable)?
    private var pause: Task<Void, Error>?
    private var pauseLength = 0.0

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
        pause?.cancel()
    }

    func syncAutomatically(onError: @escaping @Sendable (any Error) -> Void) {
        self.onError = onError
        observer = wakeUps { [weak self] in Task { await self?.wake() } }
        wake()
    }

    func wake() {
        pause?.cancel()
        (pause, pauseLength) = (nil, 0)
        sendChanges()
    }

    func sendChanges() {
        if onError != nil, pause == nil { run() }
    }

    func stop() {
        sending?.response.cancel()
    }

    func sync() async throws {
        try await run().value
    }

    @discardableResult
    private func run() -> Task<Void, Error> {
        if let sending, isOvertaken(sending.request) { sending.response.cancel() }
        if let running { return running }
        pause?.cancel()
        pause = nil
        let task = Task {
            defer { (running, errors) = (nil, []) }
            do { try await drain() } catch { errors.append(error) }
            guard let first = errors.first else {
                pauseLength = 0
                return
            }
            if let onError {
                startPause()
                for error in errors where !store.isClosed { onError(error) }
            }
            throw first
        }
        running = task
        return task
    }

    private func startPause() {
        pauseLength = min(max(pauseLength * 2, 1), 60)
        pause = Task { [weak self, sleep, pauseLength] in
            try await sleep(pauseLength)
            try await self?.endPause()
        }
    }

    private func endPause() throws {
        try Task.checkCancellation()
        pause = nil
        guard !store.read(\.pending.isEmpty) else { return }
        guard !isNextRequestStuck else { return startPause() }
        run()
    }

    private var isNextRequestStuck: Bool {
        var state = store.read(\.self)
        let next = state.nextRequest(publicAppKey: publicAppKey)
        return calls.values.contains { $0.operationId == next?.operationId }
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
            case .failed(let error) where onError != nil:
                errors.append(error)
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
            authorization = try await withTimeLimit(for: request) { try await proof(request) }
            guard authorization?.isNonBlank == true else { return .rejected }
        }
        guard try store.resolve(request, { $0.willSend(request) }) != nil else { throw CancellationError() }
        return try await withTimeLimit(for: request) { [transport, authorization] in
            try await transport(request, authorization)
        }
    }

    private func withTimeLimit<Answer: Sendable>(
        for request: Request, _ callback: @escaping @Sendable () async throws -> Answer
    ) async throws -> Answer {
        try Task.checkCancellation()
        let (answers, stream) = AsyncThrowingStream<Answer, Error>.makeStream()
        let id = UUID()
        calls[id] = request
        let call = Task { [weak self] in
            let answer: Result<Answer, Error>
            do { answer = .success(try await callback()) } catch { answer = .failure(error) }
            await self?.endCall(id)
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

    private func endCall(_ id: UUID) {
        calls[id] = nil
    }
}
