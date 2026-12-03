import Foundation

/// One message from the core: a stdout line `CHIMERALINK {json}` (SPEC §5).
///
/// Unknown message types and unknown fields are ignored so a newer core keeps working
/// with an older shell. This file only depends on Foundation (it is unit-tested on its own).
struct CoreMessage: Decodable, Equatable {
    enum Kind: String {
        case ready, show, notify, badge, quit
        case receiveMode = "receive_mode"
    }

    /// Prefix of every message line; all other stdout lines are logs.
    static let linePrefix = "CHIMERALINK "
    /// Longest message line accepted. Messages only carry short user-visible strings.
    static let maxLineBytes = 64 * 1024

    let type: String
    var port: Int?
    var token: String?
    var url: String?
    var title: String?
    var body: String?
    var transferID: String?
    var category: String?
    var count: Int?
    var mode: String?

    private enum CodingKeys: String, CodingKey {
        case type, port, token, url, title, body, category, count, mode
        case transferID = "transfer_id"
    }

    /// The message kind, or nil for a type this shell does not know.
    var kind: Kind? { Kind(rawValue: type) }

    /// Parses one stdout line. Returns nil for ordinary log lines and malformed messages.
    static func parse(_ line: String) -> CoreMessage? {
        guard line.hasPrefix(linePrefix), line.utf8.count <= maxLineBytes else { return nil }
        let json = Data(line.utf8.dropFirst(linePrefix.utf8.count))
        return try? JSONDecoder().decode(CoreMessage.self, from: json)
    }
}

/// Where the core's local API and UI live, taken from a validated `ready` message.
struct CoreEndpoint: Equatable {
    let port: Int
    let token: String
    /// The UI URL to load (`http://127.0.0.1:<port>/#token=…`).
    let uiURL: URL

    /// Validates a `ready` message: the port must be in range and the token plausible.
    /// The message's `url` is used only when it points at http://127.0.0.1:<port>;
    /// otherwise the standard UI URL is derived from port and token.
    init?(_ message: CoreMessage) {
        guard message.kind == .ready,
              let port = message.port, (1...65535).contains(port),
              let token = message.token, Validate.token(token),
              let fallback = URL(string: "http://127.0.0.1:\(port)/#token=\(token)")
        else { return nil }
        var ui = fallback
        if let raw = message.url, let url = URL(string: raw), Self.isLocalUI(url, port: port) {
            ui = url
        }
        self.port = port
        self.token = token
        self.uiURL = ui
    }

    /// True for http://127.0.0.1:<port>/… URLs (the only origin the shell trusts).
    static func isLocalUI(_ url: URL, port: Int) -> Bool {
        url.scheme?.lowercased() == "http" && url.host == "127.0.0.1" && url.port == port
            && url.user == nil && url.password == nil
    }
}

/// Validation of values that end up in local API paths or bodies.
enum Validate {
    /// A transfer ID: 32 lowercase hex characters (protocol.ValidID).
    static func transferID(_ s: String) -> Bool {
        s.utf8.count == 32 && s.utf8.allSatisfy { ($0 >= 0x30 && $0 <= 0x39) || ($0 >= 0x61 && $0 <= 0x66) }
    }

    /// A local API token: 16–256 characters of [A-Za-z0-9_-] (the core uses 64 hex chars).
    static func token(_ s: String) -> Bool {
        (16...256).contains(s.utf8.count) && s.utf8.allSatisfy { c in
            (c >= 0x30 && c <= 0x39) || (c >= 0x41 && c <= 0x5A) || (c >= 0x61 && c <= 0x7A) || c == 0x2D || c == 0x5F
        }
    }

    /// One of the receive modes the core accepts.
    static func receiveMode(_ s: String) -> Bool { ["everyone", "trusted", "off"].contains(s) }
}
