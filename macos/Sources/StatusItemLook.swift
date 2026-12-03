import AppKit

/// Wording for the number of incoming requests waiting for an answer (the core's `badge`
/// message), shared by the Dock icon and the menu bar item.
enum PendingRequests {
    /// The badge text: "1" … "99", "99+" above that; nil when nothing is waiting.
    static func badge(_ count: Int) -> String? {
        guard count > 0 else { return nil }
        return count > 99 ? "99+" : String(count)
    }

    /// "1 request waiting" / "3 requests waiting"; nil when nothing is waiting.
    static func summary(_ count: Int) -> String? {
        guard count > 0 else { return nil }
        return count == 1 ? "1 request waiting" : "\(count) requests waiting"
    }
}

/// What the menu bar item shows besides its template icon. ChimeraLink is menu-bar only while
/// its window is closed, so the Dock badge is out of sight then: the number of waiting
/// requests is also shown next to the icon and in its tooltip and VoiceOver label.
struct StatusItemLook: Equatable {
    /// The SF Symbol shown if the bundled MenuBarIcon is missing: three linked points in a
    /// triangle, the closest symbol to the ChimeraLink mark (macOS 13 and later).
    static let fallbackSymbolName = "point.3.connected.trianglepath.dotted"

    /// The core's receive mode ("everyone", "trusted" or "off"); nil until it is known.
    var receiveMode: String?
    /// Incoming requests waiting for an answer.
    var pendingCount = 0

    /// The text next to the icon: " 3" (the space keeps it clear of the icon), or "" when
    /// nothing is waiting, so the icon stands alone.
    var title: String { PendingRequests.badge(pendingCount).map { " " + $0 } ?? "" }

    /// "ChimeraLink — 3 requests waiting" while requests wait; otherwise the receive mode.
    var toolTip: String {
        if let waiting = PendingRequests.summary(pendingCount) { return "\(AppInfo.name) — \(waiting)" }
        switch receiveMode {
        case "everyone"?: return "\(AppInfo.name) — receiving from everyone"
        case "trusted"?: return "\(AppInfo.name) — receiving from trusted devices only"
        case "off"?: return "\(AppInfo.name) — receiving off"
        default: return AppInfo.name
        }
    }

    /// The VoiceOver label: "ChimeraLink", or "ChimeraLink, 3 requests waiting".
    var accessibilityLabel: String {
        PendingRequests.summary(pendingCount).map { "\(AppInfo.name), \($0)" } ?? AppInfo.name
    }

    /// Shows this look on the status item's button: the count to the right of the icon,
    /// or the icon alone.
    @MainActor
    func apply(to button: NSButton) {
        button.title = title
        button.imagePosition = title.isEmpty ? .imageOnly : .imageLeft
        button.toolTip = toolTip
        button.setAccessibilityLabel(accessibilityLabel)
    }
}
