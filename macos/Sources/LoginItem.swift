import Foundation
import ServiceManagement

/// "Open at Login" through SMAppService.mainApp (available on every macOS ChimeraLink runs
/// on, 13 and later).
enum LoginItem {
    /// Whether ChimeraLink is registered and allowed to open at login.
    static var isEnabled: Bool { SMAppService.mainApp.status == .enabled }

    /// Registers or unregisters the app as a login item and returns the resulting state.
    /// When macOS needs the user's approval, System Settings › Login Items is opened.
    @discardableResult
    static func setEnabled(_ enabled: Bool) throws -> Bool {
        let service = SMAppService.mainApp
        if enabled {
            if service.status != .enabled { try service.register() }
            if service.status == .requiresApproval { SMAppService.openSystemSettingsLoginItems() }
        } else if service.status == .enabled || service.status == .requiresApproval {
            try service.unregister()
        }
        ShellLog.info("open at login \(enabled ? "enabled" : "disabled"): status \(service.status.rawValue)")
        return service.status == .enabled
    }
}
