import Foundation
#if os(iOS) || os(macOS)
import Network
#if os(iOS)
import UIKit
let returnedToApp = UIApplication.willEnterForegroundNotification
#else
import AppKit
let returnedToApp = NSApplication.willBecomeActiveNotification
#endif

final class AppWakeUps: Sendable {
    private let network: NWPathMonitor
    private let notifications: NotificationCenter
    private nonisolated(unsafe) let observer: any NSObjectProtocol

    init(
        network: NWPathMonitor = NWPathMonitor(), notifications: NotificationCenter = .default,
        _ wake: @escaping @Sendable () -> Void
    ) {
        self.network = network
        self.notifications = notifications
        observer = notifications.addObserver(forName: returnedToApp, object: nil, queue: nil) { _ in wake() }
        network.pathUpdateHandler = { path in
            if path.status == .satisfied { wake() }
        }
        network.start(queue: .global())
    }

    deinit {
        notifications.removeObserver(observer)
        network.cancel()
    }
}
#else
struct AppWakeUps: Sendable {
    init(_ wake: @Sendable () -> Void) {}
}
#endif
