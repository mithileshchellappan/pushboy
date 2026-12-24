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
        case account, push, topics
    }

    private let sandbox = Sandbox()
    private var random: SeededGenerator
    private var backend = Backend()
    private var client: PushboyClient!
    private var account: String?
    private var hasRequestedAccount = false
    private var token: String?
    private var topics: [String: Bool] = [:]
    private var undetermined: Set<Aspect> = []
    private var lostEndpointThisLaunch = false
    private var isUnreliable = false
    private var pushIsDown = false
    private var history: [String]

    init(seed: UInt64) {
        random = SeededGenerator(seed: seed)
        history = ["seed \(seed)"]
    }

    func run() async throws {
        defer { client = nil }
        try launch()
        for _ in 1...24 {
            switch Int.random(in: 0..<10, using: &random) {
            case 0...4: try callHost()
            case 5: changeWorld()
            case 6: try launch()
            default:
                isUnreliable = true
                try await sync()
                isUnreliable = false
            }
        }
        pushIsDown = true
        for _ in 1...4 { try await sync() }
        expectAccount()
        pushIsDown = false
        for _ in 1...12 where client.pendingCount > 0 { try await sync() }
        #expect(client.pendingCount == 0 || !canClaimToken, "\(log)")
        expectAccount()
        expectPushAndTopics()
    }

    private func expectAccount() {
        guard !undetermined.contains(.account), !isRetired else { return }
        #expect(backend.account(of: client.installationId) == account, "\(log)")
        #expect(client.isIdentified == (account != nil), "\(log)")
    }

    private func expectPushAndTopics() {
        guard !isRetired else { return }
        if !undetermined.contains(.push), canClaimToken {
            #expect(backend.activeToken(of: client.installationId) == token, "\(log)")
        }
        guard !undetermined.contains(.topics) else { return }
        for (topic, subscribed) in topics {
            #expect(backend.isSubscribed(client.installationId, to: topic) == subscribed, "\(topic)\n\(log)")
        }
    }

    private var audience: String {
        hasRequestedAccount && !undetermined.contains(.account) ? account ?? "guest" : "anyone"
    }

    private var canClaimToken: Bool { token.map { backend.canClaim($0, for: client.installationId) } ?? true }
    private var isRetired: Bool { backend.isRetired(client.installationId) }
    private var log: String { history.joined(separator: "\n") }

    private func launch() throws {
        history.append("launch")
        client = nil
        lostEndpointThisLaunch = false
        client = try sandbox.client(
            proof: { [unowned self] _ in try await self.prove() },
            transport: { [unowned self] request, proof in try await self.respond(to: request, proof) }
        )
        if !undetermined.contains(.account), oneIn(2) { try changeAccount(to: account) }
    }

    private func callHost() throws {
        guard !client.isRevoked else { return }
        switch Int.random(in: 0..<12, using: &random) {
        case 0...2:
            try changeAccount(to: oneIn(2) ? "alice" : "bob")
        case 3, 4:
            try changeAccount(to: nil)
        case 5, 6:
            let byte = UInt8.random(in: 1...3, using: &random)
            history.append("token 0\(byte)")
            token = "0\(byte)"
            if lostEndpointThisLaunch { undetermined.insert(.push) } else { undetermined.remove(.push) }
            try client.didRegisterForRemoteNotifications(deviceToken: Data([byte]))
        case 7:
            history.append("invalidate")
            token = nil
            undetermined.remove(.push)
            try client.invalidateRegistration()
        case 8, 9:
            let topic = "\(oneIn(2) ? audience : "anyone") \(oneIn(2) ? "news" : "sport")"
            let subscribed = oneIn(2)
            history.append("\(topic) \(subscribed)")
            topics[topic] = subscribed
            try client.setSubscription(.publicTopic(topic), subscribed: subscribed)
        case 10:
            try client.setSubscription(.publicTopic("missing"), subscribed: true)
        default:
            if oneIn(8) {
                history.append("revoke")
                try client.revoke()
            } else {
                try client.updateNotificationPermission(oneIn(2) ? .authorized : .denied)
            }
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
        }
    }

    private func changeWorld() {
        let id = client.installationId
        let customer = oneIn(2) ? "alice" : "bob"
        let token = "0\(Int.random(in: 1...3, using: &random))"
        switch Int.random(in: 0..<8, using: &random) {
        case 0:
            history.append("endpoint claimed elsewhere")
            backend.claimElsewhere(from: id)
            undetermined.insert(.push)
            lostEndpointThisLaunch = true
        case 1:
            history.append("token rejected by APNs")
            backend.rejectToken(of: id)
            undetermined.insert(.push)
            lostEndpointThisLaunch = true
        case 2:
            history.append("\(token) held elsewhere")
            backend.holdElsewhere(token)
        case 3:
            history.append("others reconfirm")
            backend.reconfirmOthers(than: id)
        case 4:
            history.append("others change owner")
            backend.changeOtherOwners(than: id)
        case 5:
            history.append("backend assigns \(customer)")
            backend.assignOwner(of: id, to: oneIn(3) ? nil : customer)
            undetermined.formUnion([.account, .topics])
        case 6:
            history.append("\(token) reserved for \(customer)")
            backend.reserve(token, for: customer)
        default:
            history.append("account deleted")
            backend.deleteAccount(of: id)
        }
    }

    private func sync() async throws {
        do {
            try await client.sync()
            history.append("synced")
            if client.isRevoked {
                #expect(isRetired, "\(log)")
                try startNewInstallation()
            }
        } catch Failure.offline {
            history.append("offline")
        } catch let error as PushboyError {
            history.append("\(error)")
            switch error {
            case .registrationConflict, .rejected(.membership(.publicTopic("missing"), _)):
                break
            case .ownershipConflict, .rejected(.identify):
                #expect(!client.isIdentified || error != .ownershipConflict, "\(log)")
                if account != nil { undetermined.insert(.account) }
                undetermined.insert(.topics)
            case .revoked:
                try startNewInstallation()
            default:
                throw error
            }
        }
    }

    private func startNewInstallation() throws {
        try client.startNewInstallation()
        (account, hasRequestedAccount, token, topics, undetermined) = (nil, false, nil, [:], [])
    }

    private func prove() throws -> String? {
        try interrupt()
        if isUnreliable, oneIn(8) { return nil }
        if isUnreliable, oneIn(8) { throw Failure.offline }
        return "mock-proof"
    }

    private func respond(to request: Request, _ proof: String?) throws -> Response {
        history.append("  \(request.operation)")
        switch request.operation {
        case .identify(_, let customer):
            #expect(proof == "mock-proof" && (customer == account || undetermined.contains(.account)), "\(log)")
        case .invalidateRegistration:
            #expect(request.expectedRegistrationId != nil, "\(log)")
        default:
            #expect(proof == nil, "\(log)")
        }
        if pushIsDown, request.expectedRegistrationVersion != nil { throw Failure.offline }
        try interrupt()
        if isUnreliable, oneIn(5) { throw Failure.offline }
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

    private func interrupt() throws {
        guard isUnreliable else { return }
        if oneIn(4) { try callHost() }
        if oneIn(12) { changeWorld() }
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
