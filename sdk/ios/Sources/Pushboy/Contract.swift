import Foundation

public enum PushboyError: Error, Equatable {
    case invalidInput
    case installationInUse
    case proofRequired
    case identificationRequired
    case ownershipConflict
    case rejected(InstallationOperation)
    case invalidResponse
    case revoked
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

public enum InstallationOperation: Codable, Equatable, Sendable {
    case enroll
    case refresh
    case identify(namespace: String, externalId: String)
    case logout
    case membership(Topic, subscribed: Bool)
    case revoke
}

public struct Request: Equatable, Sendable {
    public let publicAppKey: String
    public let installationId: UUID
    public let operationId: UUID
    public let operation: InstallationOperation
    public let owner: Installation?

    public var expectedOwnershipVersion: Int64? {
        switch operation {
        case .identify, .logout, .membership: owner?.ownershipVersion
        default: nil
        }
    }
}

public enum Response: Sendable {
    case installation(Installation)
    case accepted
    case ownershipConflict
    case rejected
    case revoked
}

public typealias BackendProof = @Sendable (Request) async throws -> String?
public typealias Transport = @Sendable (Request, _ proof: String?) async throws -> Response
