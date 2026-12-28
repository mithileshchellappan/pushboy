import Foundation
import Pushboy
import Testing

@Test func randomHistoriesSettleOnWhatTheHostLastRequested() async throws {
    let environment = ProcessInfo.processInfo.environment
    let count = environment["PUSHBOY_HISTORIES"].flatMap(UInt64.init) ?? 400
    let recordings = environment["PUSHBOY_RECORDINGS"]
    for seed in 1...count {
        let simulation = Simulation(seed: seed, isRecorded: recordings != nil)
        try await simulation.run()
        if let recordings { try await simulation.record(in: URL(fileURLWithPath: recordings)) }
    }
}

private actor Simulation {
    private enum Aspect {
        case account, topics
    }

    private let sandbox = Sandbox()
    private var random: SeededGenerator
    private var backend: Backend
    private var client: PushboyClient!
    private var account: String?
    private var confirmedAccount: String?
    private var isLoginSent = false
    private var accountChanges = 0
    private var refusedLogin: InstallationOperation?
    private var hasRequestedAccount = false
    private var token: UInt8?
    private var isPushOn = false
    private var hasSentToken = false
    private var pushChangedElsewhere = false
    private var permission: NotificationPermission?
    private var hasSentPermission = false
    private var permissionWasOverwritten = false
    private var topics: [String: Bool] = [:]
    private var undetermined: Set<Aspect> = []
    private var ownerChangedElsewhere = false
    private var lastRequest: InstallationOperation?
    private var delayed: [Request] = []
    private var isUnreliable = false
    private var pushIsDown = false
    private var history: [String]

    init(seed: UInt64, isRecorded: Bool) {
        random = SeededGenerator(seed: seed)
        history = ["seed \(seed)"]
        let topics = ["anyone", "guest", "alice", "bob"].flatMap { ["\($0)-news", "\($0)-sport"] }
        backend = Backend(exchanges: isRecorded ? Exchanges(topics: topics) : nil)
    }

    func record(in folder: URL) throws {
        try backend.exchanges?.write(to: folder.appendingPathComponent("\(history[0]).json"))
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
        pushIsDown = true
        for _ in 1...4 { try await sync() }
        try expectAccount()
        pushIsDown = false
        for _ in 1...12 where client.pendingCount > 0 { try await sync() }
        try #require(client.pendingCount == 0 || !canClaimToken, "\(log)")
        try expectEverything()
        while !delayed.isEmpty { deliverDelayedRequest() }
        try expectEverything()
    }

    private func expectEverything() throws {
        try expectAccount()
        try expectPush()
        try expectPermission()
        try expectTopics()
    }

    private func expectAccount() throws {
        guard !undetermined.contains(.account), !isRetired else { return }
        try #require(backend.account(of: client.installationId) == account, "\(log)")
        try #require(client.isIdentified == (account != nil), "\(log)")
        try #require(client.owner == backend.installation(client.installationId), "\(log)")
    }

    private func expectPush() throws {
        guard !isRetired, canClaimToken, !isPushOn || !pushChangedElsewhere else { return }
        let id = client.installationId
        try #require(backend.activeToken(of: id) == (isPushOn ? tokenText : nil), "\(log)")
        try #require((client.registration?.valid == true) == isPushOn, "\(log)")
        try #require(pushChangedElsewhere || !isTokenHeldElsewhere, "\(log)")
    }

    private func expectPermission() throws {
        guard !isRetired, !permissionWasOverwritten else { return }
        try #require(backend.permission(of: client.installationId) == permission, "\(log)")
        try #require(client.notificationPermission == permission, "\(log)")
    }

    private func expectTopics() throws {
        guard !isRetired, !undetermined.contains(.topics) else { return }
        for (topic, subscribed) in topics {
            try #require(backend.isSubscribed(client.installationId, to: topic) == subscribed, "\(topic)\n\(log)")
        }
    }

    private var audience: String {
        hasRequestedAccount && !undetermined.contains(.account) ? account ?? "guest" : "anyone"
    }

    private var tokenText: String? { token.map { "0\($0)" } }
    private var canClaimToken: Bool { tokenText.map { backend.canClaim($0, for: client.installationId) } ?? true }
    private var isTokenHeldElsewhere: Bool {
        tokenText.map { backend.isHeld($0, otherThan: client.installationId) } ?? false
    }
    private var isRetired: Bool { backend.isRetired(client.installationId) }
    private var log: String { history.joined(separator: "\n") }

    private func launch() throws {
        history.append("launch")
        client = nil
        (hasSentToken, hasSentPermission) = (false, false)
        client = try sandbox.client(
            proof: { [unowned self] request in try await self.prove(request) },
            transport: { [unowned self] request, proof in try await self.respond(to: request, proof) }
        )
        if !undetermined.contains(.account), oneIn(2) { try changeAccount(to: account) }
        if let permission, !client.isRevoked, oneIn(2) { try reportPermission(permission) }
    }

    private func callHost() throws {
        guard !client.isRevoked else { return }
        switch Int.random(in: 0..<12, using: &random) {
        case 0...2:
            try changeAccount(to: oneIn(2) ? "alice" : "bob")
        case 3, 4:
            try changeAccount(to: nil)
        case 5, 6:
            try passToken(UInt8.random(in: 1...3, using: &random))
        case 7:
            try turnPushOff()
        case 8, 9:
            let topic = "\(oneIn(2) ? audience : "anyone")-\(oneIn(2) ? "news" : "sport")"
            let subscribed = oneIn(2)
            history.append("\(topic) \(subscribed)")
            topics[topic] = subscribed
            try client.setSubscription(.publicTopic(topic), subscribed: subscribed)
        case 10:
            try client.setSubscription(.publicTopic("missing"), subscribed: true)
        default:
            if oneIn(8), backend.exchanges == nil {
                history.append("revoke")
                (account, confirmedAccount) = (nil, nil)
                try client.revoke()
            } else {
                try reportPermission(oneIn(2) ? .authorized : .denied)
            }
        }
    }

    private func passToken(_ token: UInt8) throws {
        history.append("token 0\(token)")
        if token != self.token || !isPushOn || !hasSentToken { pushChangedElsewhere = false }
        (self.token, isPushOn, hasSentToken) = (token, true, true)
        try client.didRegisterForRemoteNotifications(deviceToken: Data([token]))
    }

    private func turnPushOff() throws {
        history.append("invalidate")
        isPushOn = false
        try client.invalidateRegistration()
    }

    private func reportPermission(_ permission: NotificationPermission) throws {
        history.append("\(permission)")
        if permission != self.permission || !hasSentPermission { permissionWasOverwritten = false }
        (self.permission, hasSentPermission) = (permission, true)
        try client.updateNotificationPermission(permission)
    }

    private func changeAccount(to customer: String?) throws {
        guard !client.isRevoked else { return }
        history.append(customer ?? "logout")
        if customer == nil || customer != account || undetermined.contains(.account) {
            topics = [:]
            undetermined.remove(.topics)
        }
        if customer == nil || customer != account && isLoginSent { confirmedAccount = nil }
        if customer != account { (isLoginSent, accountChanges) = (false, accountChanges + 1) }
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
        let active = backend.activeToken(of: id)
        let wasTokenHeldElsewhere = isTokenHeldElsewhere
        switch Int.random(in: 0..<9, using: &random) {
        case 0:
            history.append("endpoint claimed elsewhere")
            backend.claimElsewhere(from: id)
        case 1:
            history.append("token rejected by APNs")
            backend.rejectToken(of: id)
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
            history.append("others let go")
            backend.releaseOthers(than: id)
        case 6:
            history.append("backend assigns \(customer)")
            backend.assignOwner(of: id, to: oneIn(3) ? nil : customer)
            ownerChangedElsewhere = true
            undetermined.formUnion([.account, .topics])
        case 7:
            history.append("\(token) held by a legacy device of \(customer)")
            backend.holdLegacy(token, for: customer)
        default:
            history.append("account deleted")
            backend.deleteAccount(of: id)
        }
        if active != backend.activeToken(of: id) || !wasTokenHeldElsewhere && isTokenHeldElsewhere {
            pushChangedElsewhere = true
        }
    }

    private func sync() async throws {
        do {
            try await client.sync()
            history.append("synced")
            if client.isRevoked {
                try #require(isRetired, "\(log)")
                try startNewInstallation()
            }
            try expectEverything()
        } catch Failure.offline {
            history.append("offline")
            try expectAccountWasNotHeldBack()
        } catch let error as PushboyError {
            history.append("\(error)")
            switch error {
            case .registrationConflict:
                try expectAccountWasNotHeldBack()
            case .rejected(let operation) where isPushRequest(operation):
                try expectAccountWasNotHeldBack()
                if !client.isRevoked { try repeatRefused(operation) }
            case .rejected(.membership(.publicTopic("missing"), _)):
                break
            case .rejected(let login) where login == refusedLogin:
                refusedLogin = nil
            case .ownershipConflict:
                try #require(ownerChangedElsewhere, "\(log)")
                if account != nil { undetermined.insert(.account) }
                undetermined.insert(.topics)
            case .revoked:
                try startNewInstallation()
            default:
                throw error
            }
        }
        let owner = backend.installation(client.installationId)
        try #require(refusedLogin == nil, "\(log)")
        try #require(client.isIdentified == (account != nil && account == confirmedAccount), "\(log)")
        try #require(isRetired || ownerChangedElsewhere || client.owner == nil || client.owner == owner, "\(log)")
        if client.owner == owner { ownerChangedElsewhere = false }
    }

    private func expectAccountWasNotHeldBack() throws {
        if isPushRequest(lastRequest), !ownerChangedElsewhere { try expectAccount() }
    }

    private func repeatRefused(_ operation: InstallationOperation) throws {
        if case .permission = operation, let permission {
            try reportPermission(permission)
        } else if let token, oneIn(2) {
            try passToken(token)
        } else {
            try turnPushOff()
        }
    }

    private func startNewInstallation() throws {
        try client.startNewInstallation()
        (account, confirmedAccount, hasRequestedAccount, topics, undetermined) = (nil, nil, false, [:], [])
        (token, isPushOn, permission, ownerChangedElsewhere) = (nil, false, nil, false)
        permissionWasOverwritten = false
    }

    private func prove(_ request: Request) throws -> String? {
        lastRequest = request.operation
        try interrupt()
        if isUnreliable, oneIn(4) {
            refuse(request)
            return nil
        }
        if isUnreliable, oneIn(8) { throw Failure.offline }
        return "mock-proof"
    }

    private func isPushRequest(_ operation: InstallationOperation?) -> Bool {
        switch operation {
        case .register, .claim, .invalidateRegistration, .permission: true
        default: false
        }
    }

    private func refuse(_ request: Request) {
        if request.expectedRegistrationVersion != nil {
            pushChangedElsewhere = true
            delayed.removeAll { $0.expectedRegistrationVersion != nil }
        }
        guard case .identify(_, let customer) = request.operation, customer == account else { return }
        history.append("refused \(customer)")
        (refusedLogin, isLoginSent) = (request.operation, false)
        if customer != confirmedAccount { (account, confirmedAccount, topics) = (nil, nil, [:]) }
        if ownerChangedElsewhere { undetermined.formUnion([.account, .topics]) }
    }

    private func respond(to request: Request, _ proof: String?) throws -> Response {
        history.append("  \(request.operation)")
        lastRequest = request.operation
        let changes = accountChanges
        let isInvalidation = request.operation == .invalidateRegistration
        let changesRegistration = request.expectedRegistrationVersion != nil
        if case .identify(_, let customer) = request.operation {
            try #require(proof == "mock-proof" && customer == account, "\(log)")
            isLoginSent = true
        } else {
            try #require(proof == nil, "\(log)")
        }
        try #require(!isInvalidation || request.expectedRegistrationId != nil, "\(log)")
        if pushIsDown, changesRegistration { throw Failure.offline }
        try interrupt()
        if isUnreliable, oneIn(8), proof != nil || isPushRequest(request.operation) && !backend.hasApplied(request) {
            refuse(request)
            return .rejected
        }
        if isUnreliable, oneIn(5) {
            if case .membership = request.operation {} else if oneIn(2) { delayed.append(request) }
            throw Failure.offline
        }
        if changesRegistration, !isInvalidation { (pushChangedElsewhere, hasSentToken) = (false, true) }
        if case .permission = request.operation { (permissionWasOverwritten, hasSentPermission) = (false, true) }
        let response = backend.respond(to: request)
        history.append("  \(response)")
        if case .membership(.publicTopic(let topic), _) = request.operation, case .accepted = response {
            let audiences = [backend.account(of: request.installationId) ?? "guest", "anyone"]
            try #require(audiences.contains(String(topic.prefix { $0 != "-" })), "\(log)")
        }
        try interrupt()
        if isUnreliable, oneIn(5) { throw Failure.offline }
        switch (request.operation, response) {
        case (.identify, _) where changes != accountChanges, (.membership, _) where changes != accountChanges: break
        case (.invalidateRegistration, _) where isPushOn: break
        case (.identify, .installation): (confirmedAccount, isLoginSent) = (account, false)
        case (.identify, .ownershipConflict) where account == confirmedAccount: isLoginSent = false
        case (_, .installation(let owner)) where owner != request.owner: confirmedAccount = nil
        case (_, .ownershipConflict), (_, .revoked): (confirmedAccount, isLoginSent) = (nil, false)
        default: break
        }
        return response
    }

    private func deliverDelayedRequest() {
        guard let request = delayed.popLast() else { return }
        history.append("late \(request.operation)")
        history.append("  \(backend.respond(to: request))")
        if case .permission = request.operation { permissionWasOverwritten = true }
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
