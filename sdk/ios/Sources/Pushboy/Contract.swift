import Foundation

public enum PushboyError: Error, Equatable {
    case invalidInput
    case installationInUse
    case proofRequired
    case identificationRequired
    case ownershipConflict
    case registrationConflict
    case invalidResponse
    case revoked
}

public enum NotificationPermission: String, Codable, Sendable {
    case notDetermined, denied, authorized, provisional, ephemeral
}

public enum Topic: Codable, Equatable, Sendable {
    case publicTopic(String)
    case privateTopic(String)
}

public struct Installation: Codable, Equatable, Sendable {
    public let id: UUID
    public let uid: UUID
    public let ownershipVersion: Int64

    public init(id: UUID, uid: UUID, ownershipVersion: Int64) {
        self.id = id
        self.uid = uid
        self.ownershipVersion = ownershipVersion
    }
}

public struct Registration: Codable, Equatable, Sendable {
    public let id: UUID
    public let providerConfigId: UUID
    public let provider: String
    public let registrationVersion: Int64
    public let valid: Bool

    public init(id: UUID, providerConfigId: UUID, provider: String, registrationVersion: Int64, valid: Bool) {
        self.id = id
        self.providerConfigId = providerConfigId
        self.provider = provider
        self.registrationVersion = registrationVersion
        self.valid = valid
    }
}

public struct ClaimSource: Codable, Equatable, Sendable {
    public let registrationId: UUID
    public let registrationVersion: Int64
    public let ownershipVersion: Int64

    public init(registrationId: UUID, registrationVersion: Int64, ownershipVersion: Int64) {
        self.registrationId = registrationId
        self.registrationVersion = registrationVersion
        self.ownershipVersion = ownershipVersion
    }
}

public struct APNsEndpoint: Codable, Equatable, Sendable {
    public let providerConfigId: UUID
    public let token: String
}

public enum Operation: Codable, Equatable, Sendable {
    case enroll
    case refresh
    case permission(NotificationPermission)
    case identify(namespace: String, externalId: String)
    case logout
    case register(APNsEndpoint)
    case claim(APNsEndpoint, ClaimSource)
    case invalidateRegistration
    case membership(Topic, subscribed: Bool)
    case revoke

    var requiresProof: Bool {
        switch self {
        case .identify, .membership(.privateTopic, _): true
        default: false
        }
    }

    var changesRegistration: Bool {
        switch self {
        case .register, .claim, .invalidateRegistration: true
        default: false
        }
    }

    var endpoint: APNsEndpoint? {
        switch self {
        case .register(let endpoint), .claim(let endpoint, _): endpoint
        default: nil
        }
    }
}

public struct Request: Equatable, Sendable {
    public let publicAppKey: String
    public let installationId: UUID
    public let operationId: UUID
    public let operation: Operation
    public let owner: Installation?
    public let expectedRegistrationId: UUID?
    public let expectedRegistrationVersion: Int64?

    public var expectedOwnershipVersion: Int64? {
        switch operation {
        case .identify, .logout, .membership, .claim, .invalidateRegistration: owner?.ownershipVersion
        default: nil
        }
    }
}

public enum Response: Sendable {
    case installation(Installation)
    case registration(Registration)
    case registrationConflict(current: Registration?)
    case bound(ClaimSource)
    case accepted
    case ownershipConflict
    case revoked
}

public typealias BackendProof = @Sendable (Request) async throws -> String
public typealias Transport = @Sendable (Request, _ proof: String?) async throws -> Response
