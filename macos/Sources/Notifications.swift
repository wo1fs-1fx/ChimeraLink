import AppKit
import UserNotifications

/// What notification clicks and buttons ask the app to do.
@MainActor
protocol NotificationActions: AnyObject {
    func showMainWindow()
    /// POSTs to the local API (queued until the core is ready).
    func postToCore(_ path: String, _ json: [String: Any])
}

/// Posts the core's `notify` messages through UNUserNotificationCenter. Incoming
/// transfer requests get Accept / Decline buttons that answer the core directly.
@MainActor
final class NotificationController: NSObject, UNUserNotificationCenterDelegate {
    static let requestCategory = "REQUEST"
    static let acceptAction = "ACCEPT"
    static let declineAction = "DECLINE"

    weak var actions: NotificationActions?
    private var center: UNUserNotificationCenter?
    private var requestIdentifiers = Set<String>()

    /// Installs the delegate and the REQUEST category and asks for permission (macOS only
    /// prompts the first time). Disabled outside an app bundle (UNUserNotificationCenter
    /// would crash) and when CHIMERALINK_DISABLE_NOTIFICATIONS is set (tests, CI).
    func start() {
        guard Bundle.main.bundleIdentifier != nil else {
            ShellLog.info("notifications disabled: not running from an app bundle")
            return
        }
        guard ProcessInfo.processInfo.environment["CHIMERALINK_DISABLE_NOTIFICATIONS"] == nil else {
            ShellLog.info("notifications disabled by CHIMERALINK_DISABLE_NOTIFICATIONS")
            return
        }
        let center = UNUserNotificationCenter.current()
        center.delegate = self
        let accept = UNNotificationAction(identifier: Self.acceptAction, title: "Accept", options: [])
        let decline = UNNotificationAction(identifier: Self.declineAction, title: "Decline", options: [.destructive])
        center.setNotificationCategories([
            UNNotificationCategory(identifier: Self.requestCategory, actions: [accept, decline],
                                   intentIdentifiers: [], options: []),
        ])
        center.requestAuthorization(options: [.alert, .sound, .badge]) { granted, error in
            if let error {
                ShellLog.info("notification authorization failed: \(error.localizedDescription)")
            } else if !granted {
                ShellLog.info("notifications are not allowed for ChimeraLink")
            }
        }
        self.center = center
    }

    /// Shows a notification for a core `notify` message. `category` is request, received,
    /// text or failed; requests get the Accept / Decline actions.
    func post(title: String, body: String, transferID: String?, category: String) {
        guard let center else { return }
        let content = UNMutableNotificationContent()
        content.title = String(title.prefix(200))
        content.body = String(body.prefix(1000))
        content.sound = .default
        var info: [String: String] = ["category": category]
        if let transferID, Validate.transferID(transferID) {
            info["transfer_id"] = transferID
            content.threadIdentifier = transferID
        }
        content.userInfo = info
        if category == "request" { content.categoryIdentifier = Self.requestCategory }
        let identifier = info["transfer_id"].map { "\(category)-\($0)" } ?? UUID().uuidString
        if category == "request" { requestIdentifiers.insert(identifier) }
        center.add(UNNotificationRequest(identifier: identifier, content: content, trigger: nil)) { error in
            if let error { ShellLog.info("cannot show notification: \(error.localizedDescription)") }
        }
    }

    /// Removes delivered Accept / Decline prompts once no request is pending any more.
    func clearRequestPrompts() {
        guard let center, !requestIdentifiers.isEmpty else { return }
        center.removeDeliveredNotifications(withIdentifiers: Array(requestIdentifiers))
        requestIdentifiers.removeAll()
    }

    // MARK: UNUserNotificationCenterDelegate

    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, willPresent notification: UNNotification,
        withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void
    ) {
        completionHandler([.banner, .sound, .list])  // show banners even while ChimeraLink is active
    }

    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
        withCompletionHandler completionHandler: @escaping () -> Void
    ) {
        let action = response.actionIdentifier
        let info = response.notification.request.content.userInfo
        let transferID = info["transfer_id"] as? String
        let category = info["category"] as? String ?? ""
        DispatchQueue.main.async {
            self.handle(action: action, transferID: transferID, category: category)
        }
        completionHandler()
    }

    private func handle(action: String, transferID: String?, category: String) {
        let accept = transferID.flatMap { APIPath.transfer($0, "accept") }
        let decline = transferID.flatMap { APIPath.transfer($0, "decline") }
        let reveal = transferID.flatMap { APIPath.transfer($0, "reveal") }
        switch action {
        case Self.acceptAction:
            if let accept { actions?.postToCore(accept, ["trust": false]) }
        case Self.declineAction:
            if let decline { actions?.postToCore(decline, [:]) }
        case UNNotificationDefaultActionIdentifier:
            if category == "received", let reveal {
                actions?.postToCore(reveal, [:])
            } else {
                actions?.showMainWindow()
            }
        default:
            break  // dismissed
        }
    }
}
