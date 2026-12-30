import Foundation

public enum PushboyError: Error, Equatable {
    case invalidInput
    case installationInUse
    case rejected(InstallationOperation)
    case invalidResponse
    case revoked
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
    case revoke
}

public struct Request: Equatable, Sendable {
    public let publicAppKey: String
    public let installationId: UUID
    public let operationId: UUID
    public let operation: InstallationOperation
}

public enum Response: Sendable {
    case installation(Installation)
    case accepted
    case rejected
    case revoked
}

public typealias Transport = @Sendable (Request) async throws -> Response
