// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "Pushboy",
    platforms: [.iOS(.v15), .macOS(.v13)],
    products: [.library(name: "Pushboy", targets: ["Pushboy"])],
    targets: [
        .target(name: "Pushboy", resources: [.copy("PrivacyInfo.xcprivacy")]),
        .testTarget(name: "PushboyTests", dependencies: ["Pushboy"], resources: [.copy("Fixtures")])
    ]
)
