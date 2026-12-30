import Foundation
@testable import Pushboy
import Testing

@Test func everyOrderOfEventsSettlesOnWhatTheHostLastRequested() throws {
    let calls = ProcessInfo.processInfo.environment["PUSHBOY_HOST_CALLS"].flatMap(Int.init) ?? 2
    var seen: Set<[Int64]> = []
    var worlds = [World(calls: calls), World(calls: calls, tokenHeldElsewhere: "01")]
    while !worlds.isEmpty {
        worlds = try worlds.flatMap { try $0.next() }.filter { seen.insert($0.key).inserted }
        for world in worlds { try world.requireToSettle() }
    }
    #expect(seen.count > 10_000)
    #expect(Mirror(reflecting: InstallationState()).children.count == 10, "Add every new field to World.key")
}

private struct World {
    private var client = InstallationState()
    private var backend = Backend()
    private var answered: (request: Request, reply: Response)?
    private var late: Request?
    private var account: String?
    private var token: String?
    private var isPushOn = false
    private var calls: Int
    private var canRestart = true
    private var canOthersChange = true
    private var history: [String] = []

    init(calls: Int, tokenHeldElsewhere: String? = nil) {
        self.calls = calls
        if let tokenHeldElsewhere {
            history.append("\(tokenHeldElsewhere) held elsewhere")
            backend.holdElsewhere(tokenHeldElsewhere)
        }
    }

    func next() throws -> [World] {
        if let answered { return try hostCalls() + restarts() + replies(answered.reply, to: answered.request) }
        return try hostCalls() + restarts() + requests() + lateRequests() + changesByOthers()
    }

    private func after(_ event: String, _ change: (inout World) throws -> Void) rethrows -> World {
        var world = self
        world.history.append(event)
        try change(&world)
        return world
    }

    private func hostCalls() -> [World] {
        guard calls > 0 else { return [] }
        func call(_ event: String, _ change: (inout World) -> Void) -> World {
            after(event) {
                $0.calls -= 1
                change(&$0)
            }
        }
        let accounts = ["alice", "bob", nil].map { customer in
            call(customer ?? "logout") {
                $0.account = customer
                $0.client.changeOwner(customer.map { .identify(namespace: "store", externalId: $0) } ?? .logout)
            }
        }
        let tokens = ["01", "02"].map { token in call("token \(token)") { $0.pass(token) } }
        let pushOff = call("push off") {
            $0.isPushOn = false
            $0.client.invalidateRegistration()
        }
        return accounts + tokens + [pushOff]
    }

    private func restarts() -> [World] {
        guard canRestart, answered != nil || client.confirmedEndpoint != nil else { return [] }
        return [after("restart") {
            ($0.canRestart, $0.answered) = (false, nil)
            $0.client.confirmedEndpoint = nil
        }]
    }

    private func replies(_ reply: Response, to request: Request) throws -> [World] {
        try [after("reply") {
            $0.answered = nil
            try $0.receive(reply, to: request)
        }, after("reply lost") { $0.answered = nil }]
    }

    private func requests() throws -> [World] {
        var sender = self
        guard let request = sender.nextRequest() else { return [] }
        if case .identify(_, let customer) = request.operation {
            try #require([nil, customer].contains(backend.account(of: client.id)), "\(log)")
        }
        let lost = sender.after("\(request.operation) lost") { _ in }
        let answered = sender.after("\(request.operation)") { $0.answered = (request, $0.backend.respond(to: request)) }
        let delayed = sender.after("\(request.operation) delayed") { $0.late = request }
        return late == nil ? [lost, answered, delayed] : [lost, answered]
    }

    private func lateRequests() -> [World] {
        late.map { late in
            [after("late \(late.operation)") {
                $0.late = nil
                _ = $0.backend.respond(to: late)
            }]
        } ?? []
    }

    private func changesByOthers() -> [World] {
        guard canOthersChange else { return [] }
        func others(_ event: String, _ change: (inout Backend) -> Void) -> World {
            after("others \(event)") {
                $0.canOthersChange = false
                change(&$0.backend)
            }
        }
        if ["01", "02"].contains(where: { backend.isHeld($0, otherThan: client.id) }) {
            return [
                others("reconfirm") { $0.reconfirmOthers(than: client.id) },
                others("change owner") { $0.changeOtherOwners(than: client.id) },
                others("let go") { $0.releaseOthers(than: client.id) }
            ]
        }
        return backend.activeToken(of: client.id) == "01" ? [] : [others("hold 01") { $0.holdElsewhere("01") }]
    }

    func requireToSettle() throws {
        var world = self
        world.answered = nil
        try world.settle()
        try world.requireWishes()
        if let late {
            world = world.after("late \(late.operation)") { _ = $0.backend.respond(to: late) }
            try world.requireWishes()
        }
        guard isPushOn, let token else { return }
        world = world.after("next launch") {
            $0.client.confirmedEndpoint = nil
            $0.pass(token)
        }
        try world.settle()
        try world.requireWishes()
        try #require(!world.backend.isHeld(token, otherThan: client.id), "\(world.log)")
    }

    private func requireWishes() throws {
        try #require(backend.account(of: client.id) == account, "\(log)")
        try #require(client.isIdentified == (account != nil), "\(log)")
        try #require(client.confirmedOwner == backend.installation(client.id), "\(log)")
        try #require(backend.activeToken(of: client.id) == (isPushOn ? token : nil), "\(log)")
        try #require((client.registration?.valid == true) == isPushOn, "\(log)")
        if canOthersChange, let token { try #require(!backend.isHeld(token, otherThan: client.id), "\(log)") }
    }

    private mutating func pass(_ token: String) {
        (self.token, isPushOn) = (token, true)
        client.register(APNsEndpoint(providerConfigId: route, token: token))
    }

    private mutating func settle() throws {
        for _ in 1...20 {
            guard let request = nextRequest() else { return }
            try receive(backend.respond(to: request), to: request)
        }
        try #require(client.pending.isEmpty, "\(log)")
    }

    private mutating func nextRequest() -> Request? {
        guard let request = client.nextRequest(publicAppKey: "app") else { return nil }
        client.willSend(request)
        return request
    }

    private mutating func receive(_ reply: Response, to request: Request) throws {
        guard client.pending.contains(where: { $0.id == request.operationId }) else { return }
        do {
            _ = try client.apply(reply, to: request)
        } catch {
            Issue.record(error, "\(log)")
            throw error
        }
    }

    private var log: String { history.joined(separator: "\n") }

    var key: [Int64] {
        var numbers: [UUID: Int64] = [:]
        func number(_ id: UUID?) -> Int64 {
            guard let id else { return -1 }
            let next = Int64(numbers.count)
            numbers[id, default: next] += 0
            return numbers[id]!
        }
        func values(_ operation: InstallationOperation?) -> [Int64] {
            switch operation {
            case .enroll: [1]
            case .refresh: [2]
            case .logout: [3]
            case .identify(_, let customer): [customer == "alice" ? 4 : 5]
            case .invalidateRegistration: [6]
            case .register(let endpoint): [7, Int64(endpoint.token)!]
            case .claim(let endpoint, let source):
                [8, Int64(endpoint.token)!, number(source.registrationId), source.registrationVersion, source.ownershipVersion]
            default: [0]
            }
        }
        func kind(of reply: Response?) -> Int64 {
            switch reply {
            case nil: 0
            case .installation, .registration: 1
            case .bound: 2
            case .accepted: 3
            case .registrationConflict, .ownershipConflict: 4
            case .rejected, .revoked: 5
            }
        }
        let requests = [answered?.request, late].compactMap { $0 }
        var key = [number(client.owner?.uid), client.owner?.ownershipVersion ?? -1] + values(client.ownership)
        key += [number(client.registration?.id), client.registration?.registrationVersion ?? -1]
        key += [client.registration?.valid == true ? 1 : 0, Int64(client.confirmedEndpoint?.token ?? "0")!]
        key += client.pending.flatMap { [number($0.id), $0.id == client.sentLogin ? 1 : 0] + values($0.operation) }
        key += [-2, kind(of: answered?.reply), late == nil ? 0 : 1]
        key += requests.flatMap {
            [number($0.operationId), $0.expectedOwnershipVersion ?? -1, number($0.expectedRegistrationId),
             $0.expectedRegistrationVersion ?? -1] + values($0.operation)
        }
        key += backend.key(of: client.id, client.pending.map(\.id) + requests.map(\.operationId), number)
        key += [account == nil ? 0 : account == "alice" ? 1 : 2, Int64(token ?? "0")!, isPushOn ? 1 : 0]
        return key + [Int64(calls), canRestart ? 1 : 0, canOthersChange ? 1 : 0]
    }
}
