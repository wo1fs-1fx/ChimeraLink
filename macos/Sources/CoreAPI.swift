import Foundation

/// Small client for the core's local API (SPEC §4) on http://127.0.0.1:<port>.
///
/// Every request carries the `X-ChimeraLink-Token` header and never goes through a proxy.
/// Completions run on the main actor; failures are logged, so callers that do not care
/// about the result can fire and forget.
@MainActor
final class CoreAPI {
    struct Failure: Error, CustomStringConvertible {
        let status: Int  // 0 when no HTTP response was received
        let message: String
        var description: String { status == 0 ? message : "HTTP \(status): \(message)" }
    }

    typealias Completion = @MainActor (Result<Any?, Failure>) -> Void

    let port: Int
    private let token: String
    private let session: URLSession

    init(endpoint: CoreEndpoint) {
        port = endpoint.port
        token = endpoint.token
        let config = URLSessionConfiguration.ephemeral
        config.connectionProxyDictionary = [:]  // the local API must never be proxied
        config.timeoutIntervalForRequest = 120  // staging large folders can take a while
        config.httpCookieStorage = nil
        config.urlCache = nil
        config.requestCachePolicy = .reloadIgnoringLocalCacheData
        session = URLSession(configuration: config)
    }

    deinit {
        session.finishTasksAndInvalidate()
    }

    /// Sends `method path` with an optional JSON body. POST/PATCH always send a body
    /// (`{}` by default). `path` must be a local API path (`/api/local/…`).
    func send(_ method: String, _ path: String, json: [String: Any]? = nil, completion: Completion? = nil) {
        let request: URLRequest
        switch makeRequest(method, path, json: json) {
        case .success(let built):
            request = built
        case .failure(let failure):
            ShellLog.info("\(method) \(path) not sent: \(failure)")
            completion?(.failure(failure))
            return
        }
        let session = self.session
        Task {
            let result: Result<Any?, Failure>
            do {
                let (data, response) = try await session.data(for: request)
                result = Self.result(data: data, response: response)
            } catch {
                result = .failure(Failure(status: 0, message: error.localizedDescription))
            }
            if case .failure(let failure) = result {
                ShellLog.info("\(method) \(path) failed: \(failure)")
            }
            completion?(result)
        }
    }

    func get(_ path: String, completion: @escaping Completion) { send("GET", path, completion: completion) }

    func post(_ path: String, _ json: [String: Any] = [:], completion: Completion? = nil) {
        send("POST", path, json: json, completion: completion)
    }

    func patch(_ path: String, _ json: [String: Any], completion: Completion? = nil) {
        send("PATCH", path, json: json, completion: completion)
    }

    private func makeRequest(_ method: String, _ path: String, json: [String: Any]?) -> Result<URLRequest, Failure> {
        guard path.hasPrefix("/api/local/"), !path.contains(".."), !path.contains("?"), !path.contains("#"),
              let url = URL(string: "http://127.0.0.1:\(port)\(path)") else {
            return .failure(Failure(status: 0, message: "invalid local API path"))
        }
        var request = URLRequest(url: url)
        request.httpMethod = method
        request.setValue(token, forHTTPHeaderField: "X-ChimeraLink-Token")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        if let body = json ?? ((method == "POST" || method == "PATCH") ? [:] : nil) {
            guard JSONSerialization.isValidJSONObject(body), let data = try? JSONSerialization.data(withJSONObject: body) else {
                return .failure(Failure(status: 0, message: "body is not valid JSON"))
            }
            request.httpBody = data
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        return .success(request)
    }

    private static func result(data: Data, response: URLResponse) -> Result<Any?, Failure> {
        guard let http = response as? HTTPURLResponse else {
            return .failure(Failure(status: 0, message: "no HTTP response"))
        }
        let object = data.isEmpty ? nil : try? JSONSerialization.jsonObject(with: data)
        guard (200..<300).contains(http.statusCode) else {
            let message = (object as? [String: Any])?["error"] as? String
                ?? HTTPURLResponse.localizedString(forStatusCode: http.statusCode)
            return .failure(Failure(status: http.statusCode, message: String(message.prefix(500))))
        }
        return .success(object)
    }
}

/// Local API paths used by the shell (SPEC §4.2).
enum APIPath {
    static let state = "/api/local/state"
    static let stage = "/api/local/stage"
    static let settings = "/api/local/settings"
    static let openDownloadDir = "/api/local/open-download-dir"

    /// `/api/local/transfers/<id>/<action>`, or nil when `id` is not a valid transfer ID.
    static func transfer(_ id: String, _ action: String) -> String? {
        Validate.transferID(id) ? "/api/local/transfers/\(id)/\(action)" : nil
    }
}
