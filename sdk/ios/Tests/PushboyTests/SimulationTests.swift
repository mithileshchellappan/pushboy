import Foundation
import Pushboy
import Testing

@Test func randomHistoriesSettleOnWhatTheHostLastRequested() async throws {
    for seed in 1...400 {
        try await Simulation(seed: UInt64(seed)).run()
    }
}

private actor Simulation {
    private enum Aspect {
        case account, topics
    }

    private let sandbox = Sandbox()
    private var random: SeededGenerator
    private var backend = Backend()
    private var client: PushboyClient!
    private var account: String?
    private var hasRequestedAccount = false
    private var topics: [String: Bool] = [:]
    private var undetermined: Set<Aspect> = []
    private var ownerChangedElsewhere = false
    private var delayed: [Request] = []
    private var isUnreliable = false
    private var history: [String]

    init(seed: UInt64) {
        random = SeededGenerator(seed: seed)
        history = ["seed \(seed)"]
    }

    func run() async throws {
        defer { client = nil }
        try launch()
        for _ in 1...24 {
            switch Int.random(in: 0..<11, using: &random) {
            case 0...4: try callHost()
            case 5: changeWorld()
            case 6: try launch()
            case 7: deliverDelayedRequest()
            default:
                isUnreliable = true
                try await sync()
                isUnreliable = false
            }
        }
        for _ in 1...12 where client.pendingCount > 0 { try await sync() }
        #expect(client.pendingCount == 0, "\(log)")
        while !delayed.isEmpty { deliverDelayedRequest() }
        expectAccountAndTopics()
    }

    private func expectAccountAndTopics() {
        guard !isRetired else { return }
        if !undetermined.contains(.account) {
            #expect(backend.account(of: client.installationId) == account, "\(log)")
            #expect(client.isIdentified == (account != nil), "\(log)")
            #expect(ownerChangedElsewhere || client.owner == backend.installation(client.installationId), "\(log)")
        }
        guard !undetermined.contains(.topics) else { return }
        for (topic, subscribed) in topics {
            #expect(backend.isSubscribed(client.installationId, to: topic) == subscribed, "\(topic)\n\(log)")
        }
    }

    private var audience: String {
        hasRequestedAccount && !undetermined.contains(.account) ? account ?? "guest" : "anyone"
    }

    private var isRetired: Bool { backend.isRetired(client.installationId) }
    private var log: String { history.joined(separator: "\n") }

    private func launch() throws {
        history.append("launch")
        client = nil
        client = try sandbox.client(
            proof: { [unowned self] _ in try await self.prove() },
            transport: { [unowned self] request, proof in try await self.respond(to: request, proof) }
        )
        if !undetermined.contains(.account), oneIn(2) { try changeAccount(to: account) }
    }

    private func callHost() throws {
        guard !client.isRevoked else { return }
        switch Int.random(in: 0..<9, using: &random) {
        case 0...2:
            try changeAccount(to: oneIn(2) ? "alice" : "bob")
        case 3, 4:
            try changeAccount(to: nil)
        case 5, 6:
            let topic = "\(oneIn(2) ? audience : "anyone") \(oneIn(2) ? "news" : "sport")"
            let subscribed = oneIn(2)
            history.append("\(topic) \(subscribed)")
            topics[topic] = subscribed
            try client.setSubscription(.publicTopic(topic), subscribed: subscribed)
        case 7:
            try client.setSubscription(.publicTopic("missing"), subscribed: true)
        default:
            guard oneIn(8) else { return }
            history.append("revoke")
            try client.revoke()
        }
    }

    private func changeAccount(to customer: String?) throws {
        guard !client.isRevoked else { return }
        history.append(customer ?? "logout")
        if customer == nil || customer != account || undetermined.contains(.account) {
            topics = [:]
            undetermined.remove(.topics)
        }
        account = customer
        hasRequestedAccount = true
        undetermined.remove(.account)
        if let customer {
            try client.identify(namespace: "store", externalId: customer)
        } else {
            try client.logout()
            #expect(!client.isIdentified, "\(log)")
        }
    }

    private func changeWorld() {
        let id = client.installationId
        guard oneIn(2) else {
            history.append("account deleted")
            return backend.deleteAccount(of: id)
        }
        let customer = oneIn(3) ? nil : oneIn(2) ? "alice" : "bob"
        history.append("backend assigns \(customer ?? "a guest")")
        backend.assignOwner(of: id, to: customer)
        ownerChangedElsewhere = true
        undetermined.formUnion([.account, .topics])
    }

    private func sync() async throws {
        do {
            try await client.sync()
            history.append("synced")
            if client.isRevoked {
                #expect(isRetired, "\(log)")
                return try startNewInstallation()
            }
            expectAccountAndTopics()
            ownerChangedElsewhere = client.owner != backend.installation(client.installationId)
        } catch Failure.offline {
            history.append("offline")
        } catch let error as PushboyError {
            history.append("\(error)")
            switch error {
            case .rejected(.membership(.publicTopic("missing"), _)):
                break
            case .ownershipConflict:
                #expect(ownerChangedElsewhere && !client.isIdentified, "\(log)")
                ownerChangedElsewhere = client.owner != backend.installation(client.installationId)
                if account != nil { undetermined.insert(.account) }
                undetermined.insert(.topics)
            case .rejected(.identify) where !client.isIdentified:
                (account, topics) = (nil, [:])
            case .rejected(.identify):
                if ownerChangedElsewhere { undetermined.formUnion([.account, .topics]) }
            case .revoked:
                try startNewInstallation()
            default:
                throw error
            }
        }
    }

    private func startNewInstallation() throws {
        try client.startNewInstallation()
        (account, hasRequestedAccount, topics, undetermined, ownerChangedElsewhere) = (nil, false, [:], [], false)
    }

    private func prove() throws -> String? {
        try interrupt()
        if isUnreliable, oneIn(8) { return nil }
        if isUnreliable, oneIn(8) { throw Failure.offline }
        return "mock-proof"
    }

    private func respond(to request: Request, _ proof: String?) throws -> Response {
        history.append("  \(request.operation)")
        if case .identify(_, let customer) = request.operation {
            #expect(proof == "mock-proof" && (customer == account || undetermined.contains(.account)), "\(log)")
        } else {
            #expect(proof == nil, "\(log)")
        }
        try interrupt()
        if isUnreliable, oneIn(5) {
            if case .membership = request.operation {} else if oneIn(2) { delayed.append(request) }
            throw Failure.offline
        }
        let response = backend.respond(to: request)
        history.append("  \(response)")
        if case .membership(.publicTopic(let topic), _) = request.operation, case .accepted = response {
            let audiences = [backend.account(of: request.installationId) ?? "guest", "anyone"]
            #expect(audiences.contains(String(topic.prefix { $0 != " " })), "\(log)")
        }
        try interrupt()
        if isUnreliable, oneIn(5) { throw Failure.offline }
        return response
    }

    private func deliverDelayedRequest() {
        guard let request = delayed.popLast() else { return }
        history.append("late \(request.operation)")
        history.append("  \(backend.respond(to: request))")
    }

    private func interrupt() throws {
        guard isUnreliable else { return }
        if oneIn(4) { try callHost() }
        if oneIn(12) { changeWorld() }
        if oneIn(12) { deliverDelayedRequest() }
    }

    private func oneIn(_ count: Int) -> Bool {
        Int.random(in: 0..<count, using: &random) == 0
    }
}

private struct SeededGenerator: RandomNumberGenerator {
    private var state: UInt64

    init(seed: UInt64) {
        state = seed &* 0x9E37_79B9_7F4A_7C15 | 1
    }

    mutating func next() -> UInt64 {
        state ^= state << 13
        state ^= state >> 7
        state ^= state << 17
        return state
    }
}
