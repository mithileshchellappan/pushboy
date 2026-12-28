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
        nonisolated(unsafe) var connection = Connection()
        network.pathUpdateHandler = { path in
            let interface = path.status == .satisfied ? path.availableInterfaces.first?.name : nil
            if connection.isNew(on: interface) { wake() }
        }
        network.start(queue: DispatchQueue(label: "pushboy.network"))
    }

    deinit {
        notifications.removeObserver(observer)
        network.cancel()
    }
}

struct Connection {
    private var interface: String??

    mutating func isNew(on interface: String?) -> Bool {
        defer { self.interface = interface }
        guard let last = self.interface else { return false }
        return interface != nil && interface != last
    }
}
#else
struct AppWakeUps: Sendable {
    init(_ wake: @Sendable () -> Void) {}
}
#endif
