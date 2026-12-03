import Foundation

/// What a `chimeralink://` URL asks the app to do (notification / CLI hand-off links).
enum URLAction: Equatable {
    /// `chimeralink://open`: bring the window up.
    case show
    /// `chimeralink://reveal/<transfer id>`: show the received item in Finder.
    case reveal(transferID: String)

    /// Parses a chimeralink:// URL; nil for any other scheme, host or shape.
    init?(url: URL) {
        guard url.scheme?.lowercased() == "chimeralink" else { return nil }
        let parts = url.path.split(separator: "/").map(String.init)
        switch url.host?.lowercased() {
        case "open"?, "show"?:
            guard parts.isEmpty else { return nil }
            self = .show
        case "reveal"?:
            guard parts.count == 1 else { return nil }
            let id = parts[0].lowercased()
            guard Validate.transferID(id) else { return nil }
            self = .reveal(transferID: id)
        default:
            return nil
        }
    }
}

/// URLs the shell is willing to hand to the default browser or mail client.
enum ExternalURL {
    static func isOpenable(_ url: URL) -> Bool {
        switch url.scheme?.lowercased() {
        case "http"?, "https"?:
            return !(url.host ?? "").isEmpty
        case "mailto"?:
            return true
        default:
            return false
        }
    }
}
