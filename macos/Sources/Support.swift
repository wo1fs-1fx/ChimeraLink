import AppKit

/// Facts about the running app.
enum AppInfo {
    static let name = "ChimeraLink"

    /// CFBundleShortVersionString of the bundle ("0.0.0" when run outside a bundle).
    static var version: String {
        (Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String) ?? "0.0.0"
    }

    /// Developer mode (`CHIMERALINK_DEBUG` set): enables the Web Inspector.
    static var isDebug: Bool { ProcessInfo.processInfo.environment["CHIMERALINK_DEBUG"] != nil }
}

/// The shell's own surfaces in the Chimera look: dark only, like Chimera and the web UI.
enum Theme {
    /// Chimera's graphite (`--graphite`, #1b1e21), the web UI's background. The window and
    /// the web view show it wherever the page has not drawn (yet), so opening, reloading or
    /// resizing the window never flashes white.
    static let graphite = NSColor(srgbRed: 0x1B / 255.0, green: 0x1E / 255.0, blue: 0x21 / 255.0, alpha: 1)

    /// Dark Aqua for everything the app shows: the window and its sheets, alerts, open
    /// panels, the About panel and menus.
    static let appearanceName: NSAppearance.Name = .darkAqua

    static var appearance: NSAppearance? { NSAppearance(named: appearanceName) }
}

@MainActor
enum AppActivation {
    /// Brings the app to the front (cooperative activation on macOS 14+).
    static func activate() {
        if #available(macOS 14.0, *) {
            NSApp.activate()
        } else {
            NSApp.activate(ignoringOtherApps: true)
        }
    }
}

/// Conversions from file URLs (open panels, drags, Apple events) to POSIX paths.
enum FileURLs {
    /// Absolute path of a file URL, resolving file reference URLs; nil for anything else.
    static func path(of url: URL) -> String? {
        guard url.isFileURL else { return nil }
        let resolved = (url as NSURL).filePathURL ?? url
        let path = resolved.path
        return path.hasPrefix("/") ? path : nil
    }

    static func paths(of urls: [URL]) -> [String] {
        urls.compactMap(path(of:))
    }

    /// File paths carried by a drag (file URLs only).
    static func paths(on pasteboard: NSPasteboard) -> [String] {
        let objects = pasteboard.readObjects(forClasses: [NSURL.self], options: [.urlReadingFileURLsOnly: true])
        return paths(of: (objects as? [URL]) ?? [])
    }

    /// Whether a drag carries at least one file URL.
    static func hasFiles(on pasteboard: NSPasteboard) -> Bool {
        pasteboard.canReadObject(forClasses: [NSURL.self], options: [.urlReadingFileURLsOnly: true])
    }
}
