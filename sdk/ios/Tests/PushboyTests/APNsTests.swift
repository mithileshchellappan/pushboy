import Foundation
import Pushboy
import Testing

@Test func concurrentSyncSerializesDuplicateCallbacksAndRotationWhileDenied() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let gate = Gate()
    let first = UUID()
    let second = UUID()
    let client = try sandbox.client { request, _ in
        await history.record(request)
        switch request.operation {
        case .enroll, .permission(.denied): return request.installed()
        case .register(let endpoint) where endpoint.token == "000aff":
            #expect(request.expectedRegistrationId == nil)
            #expect(request.expectedRegistrationVersion == 0)
            await gate.pause()
            return request.registered(first)
        case .register(let endpoint) where endpoint.token == "fe":
            #expect(request.expectedRegistrationId == first)
            #expect(request.expectedRegistrationVersion == 1)
            return request.registered(second)
        default: throw Failure.unexpected
        }
    }
    let bytes = Data([0, 10, 255])
    try await client.updateNotificationPermission(.denied)
    try await client.didRegisterForRemoteNotifications(deviceToken: bytes)
    let sync = Task { try await client.sync() }
    await gate.waitUntilPaused()
    try await client.didRegisterForRemoteNotifications(deviceToken: bytes)
    try await client.didRegisterForRemoteNotifications(deviceToken: Data([254]))
    async let concurrent: Void = client.sync()
    #expect(await client.pendingCount == 2)
    await gate.release()
    try await concurrent
    try await sync.value
    try await client.didRegisterForRemoteNotifications(deviceToken: Data([254]))
    #expect(await client.pendingCount == 0)
    #expect(await client.registration?.id == second)
    #expect(await client.notificationPermission == .denied)
    #expect(await client.owner?.ownershipVersion == 1)
    let requests = await history.requests
    #expect(requests.count == 4)
    #expect(Set(requests.map(\.operationId)).count == 4)
}

@Test func ambiguousRotationIsRetriedBeforeNewTokenAfterRestart() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let registrationId = UUID()
    let rotatedId = UUID()
    do {
        let client = try sandbox.client { request, _ in
            if request.operation == .enroll { return request.installed() }
            if request.expectedRegistrationVersion == 0 { return request.registered(registrationId) }
            await history.record(request)
            throw Failure.offline
        }
        try await client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        try await client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
        await #expect(throws: Failure.offline) { try await client.sync() }
        try await client.didRegisterForRemoteNotifications(deviceToken: Data([3]))
    }
    let client = try sandbox.client { request, _ in
        guard case .register(let endpoint) = request.operation else { throw Failure.unexpected }
        if endpoint.token == "02" {
            #expect(await history.requests == [request])
            #expect(request.expectedRegistrationId == registrationId)
            return request.registered(rotatedId)
        }
        #expect(endpoint.token == "03")
        #expect(request.expectedRegistrationId == rotatedId)
        #expect(request.expectedRegistrationVersion == 2)
        return request.registered()
    }
    try await client.sync()
    #expect(await client.registration?.registrationVersion == 3)
    #expect(await client.notificationPermission == nil)
}

@Test func logoutPreservesRegistrationAndInvalidConfirmationCanRecover() async throws {
    let sandbox = Sandbox()
    let registrationId = UUID()
    let token = Data([42])
    let client = try sandbox.client { request, _ in
        switch request.operation {
        case .enroll: return request.installed()
        case .logout: return request.installed(version: 2)
        case .register:
            return request.registered(registrationId, valid: request.expectedRegistrationVersion != 1)
        default: throw Failure.unexpected
        }
    }
    try await client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.logout()
    try await client.sync()
    #expect(await client.registration?.id == registrationId)
    try await client.didRegisterForRemoteNotifications(deviceToken: token, reconfirm: true)
    try await client.sync()
    #expect(await client.registration?.valid == false)
    try await client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    #expect(await client.registration?.valid == true)
    #expect(await client.registration?.registrationVersion == 3)
}

@Test func explicitInvalidationUsesBothVersionsAndAllowsTheSameTokenAgain() async throws {
    let sandbox = Sandbox()
    let id = UUID()
    let token = Data([12])
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        switch request.operation {
        case .enroll, .permission: return request.installed()
        case .register: return request.registered(id)
        case .invalidateRegistration:
            #expect(request.expectedOwnershipVersion == 1)
            #expect(request.expectedRegistrationId == id)
            #expect(request.expectedRegistrationVersion == 1)
            await history.record(request)
            return .accepted
        default: throw Failure.unexpected
        }
    }
    try await client.updateNotificationPermission(.authorized)
    try await client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.invalidateRegistration()
    try await client.invalidateRegistration()
    try await client.sync()
    #expect(await client.registration?.valid == false)
    #expect(await client.notificationPermission == .authorized)
    #expect(await history.requests.count == 1)
    try await client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    #expect(await client.registration?.registrationVersion == 2)
    #expect(await client.registration?.valid == true)
}

@Test func claimedSourceRefreshesBeforeRotationAndLogoutAcrossRestart() async throws {
    let sandbox = Sandbox()
    let source = UUID()
    let history = Recorder()
    do {
        let client = try sandbox.client { request, _ in
            if request.operation == .enroll { return request.installed() }
            if request.expectedRegistrationVersion == 0 { return request.registered(source) }
            await history.record(request)
            if request.expectedRegistrationVersion == 1 {
                return .registrationConflict(current: Registration(
                    id: source, providerConfigId: route, provider: "apns", registrationVersion: 2, valid: false
                ))
            }
            throw Failure.offline
        }
        try await client.didRegisterForRemoteNotifications(deviceToken: Data([1]))
        try await client.didRegisterForRemoteNotifications(deviceToken: Data([2]))
        try await client.logout()
        await #expect(throws: Failure.offline) { try await client.sync() }
    }
    let attempts = await history.requests
    try #require(attempts.count == 2)
    #expect(attempts[0].operation == attempts[1].operation)
    #expect(attempts[0].operationId != attempts[1].operationId)
    #expect(attempts[1].expectedRegistrationId == source)
    #expect(attempts[1].expectedRegistrationVersion == 2)
    let resumed = try sandbox.client { request, _ in
        if request.operation == .logout { return request.installed(version: 2) }
        #expect(request == attempts[1])
        return request.registered()
    }
    try await resumed.sync()
    #expect(await resumed.registration?.registrationVersion == 3)
    #expect(await resumed.owner?.ownershipVersion == 2)
    #expect(await resumed.pendingCount == 0)
}

@Test func sameTokenReconfirmationRetriesAfterAnotherInstallationClaimsIt() async throws {
    let sandbox = Sandbox()
    let history = Recorder()
    let id = UUID()
    let token = Data([42])
    let client = try sandbox.client { request, _ in
        if request.operation == .enroll { return request.installed() }
        await history.record(request)
        if request.expectedRegistrationVersion == 1 {
            return .registrationConflict(current: Registration(
                id: id, providerConfigId: route, provider: "apns", registrationVersion: 2, valid: false
            ))
        }
        return request.registered(id)
    }
    try await client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    try await client.didRegisterForRemoteNotifications(deviceToken: token, reconfirm: true)
    try await client.sync()

    let requests = await history.requests
    #expect(await client.registration?.valid == true)
    #expect(await client.registration?.registrationVersion == 3)
    try #require(requests.count == 3)
    #expect(requests[2].operation == requests[1].operation)
    #expect(requests[2].operationId != requests[1].operationId)
    #expect(requests[2].expectedRegistrationId == id)
    #expect(requests[2].expectedRegistrationVersion == 2)
}

private enum ReconfirmationScenario: CaseIterable, Sendable {
    case alreadyValid, queuedRotation, queuedInvalidation
}

@Test(arguments: ReconfirmationScenario.allCases)
private func reconfirmationConflictSkipsUnneededRetries(_ scenario: ReconfirmationScenario) async throws {
    let sandbox = Sandbox()
    let id = UUID()
    let token = Data([42])
    let history = Recorder()
    let client = try sandbox.client { request, _ in
        if request.operation == .enroll { return request.installed() }
        await history.record(request)
        switch request.expectedRegistrationVersion {
        case 0: return request.registered(id)
        case 1:
            return .registrationConflict(current: Registration(
                id: id, providerConfigId: route, provider: "apns", registrationVersion: 2,
                valid: scenario == .alreadyValid
            ))
        case 2:
            #expect(request.expectedRegistrationId == id)
            switch (scenario, request.operation) {
            case (.queuedRotation, .register(let endpoint)) where endpoint.token == "ff":
                return request.registered()
            case (.queuedInvalidation, .invalidateRegistration):
                return .accepted
            default: throw Failure.unexpected
            }
        default: throw Failure.unexpected
        }
    }
    try await client.didRegisterForRemoteNotifications(deviceToken: token)
    try await client.sync()
    try await client.didRegisterForRemoteNotifications(deviceToken: token, reconfirm: true)
    switch scenario {
    case .alreadyValid: break
    case .queuedRotation: try await client.didRegisterForRemoteNotifications(deviceToken: Data([255]))
    case .queuedInvalidation: try await client.invalidateRegistration()
    }
    try await client.sync()
    #expect(await history.requests.count == (scenario == .alreadyValid ? 2 : 3))
    #expect(await client.registration?.valid == (scenario != .queuedInvalidation))
}
