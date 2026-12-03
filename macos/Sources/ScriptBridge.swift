import AppKit
@preconcurrency import WebKit

/// The `chimeralink` script message handler (SPEC §5.1):
///
///     const reply = await window.webkit.messageHandlers.chimeralink.postMessage({action, ...})
///
/// Only the ChimeraLink UI itself (main frame, http://127.0.0.1:<port>) may use it. Replies
/// are plain JSON-compatible dictionaries; failures reject the JS promise with a message.
@MainActor
final class ScriptBridge: NSObject, WKScriptMessageHandlerWithReply {
    private weak var controller: MainWindowController?

    init(controller: MainWindowController) {
        self.controller = controller
    }

    func userContentController(_ userContentController: WKUserContentController, didReceive message: WKScriptMessage,
                               replyHandler: @escaping @MainActor (Any?, String?) -> Void) {
        guard let controller, controller.isTrusted(message.frameInfo) else {
            replyHandler(nil, "chimeralink bridge: not allowed from this page")
            return
        }
        guard let body = message.body as? [String: Any], let action = body["action"] as? String else {
            replyHandler(nil, "chimeralink bridge: expected {action: string}")
            return
        }
        handle(action, body, controller: controller) { result in
            switch result {
            case .success(let value): replyHandler(value, nil)
            case .failure(let error): replyHandler(nil, "chimeralink bridge: \(error.message)")
            }
        }
    }

    struct BridgeError: Error {
        let message: String
    }

    private func handle(_ action: String, _ body: [String: Any], controller: MainWindowController,
                        reply: @escaping (Result<[String: Any], BridgeError>) -> Void) {
        switch action {
        case "info":
            reply(.success(["shell": "mac", "version": AppInfo.version]))

        case "pickFiles", "pickFolder", "pickDirectory":
            guard let window = controller.window, window.attachedSheet == nil else {
                reply(.failure(BridgeError(message: "another dialog is already open")))
                return
            }
            let options = action == "pickFiles" ? FilePanels.files
                : action == "pickFolder" ? FilePanels.folders : FilePanels.downloadFolder
            FilePanels.choose(options, attachedTo: window.isVisible ? window : nil) { urls in
                let paths = FileURLs.paths(of: urls)
                if action == "pickDirectory" {
                    let path: Any = paths.first ?? NSNull()
                    reply(.success(["path": path]))
                } else {
                    reply(.success(["paths": paths]))
                }
            }

        case "takeDroppedPaths":
            reply(.success(["paths": controller.webView.takeDroppedPaths()]))

        case "openExternal":
            guard let raw = body["url"] as? String, raw.utf8.count <= 8192, let url = URL(string: raw),
                  ExternalURL.isOpenable(url) else {
                reply(.failure(BridgeError(message: "openExternal needs an http(s) or mailto url")))
                return
            }
            NSWorkspace.shared.open(url)
            reply(.success([:]))

        case "getLaunchAtLogin":
            // Always supported now that ChimeraLink needs macOS 13 (SMAppService); the key
            // stays for the UI (SPEC §5.1).
            reply(.success(["enabled": LoginItem.isEnabled, "supported": true]))

        case "setLaunchAtLogin":
            guard let enabled = body["enabled"] as? Bool else {
                reply(.failure(BridgeError(message: "setLaunchAtLogin needs {enabled: bool}")))
                return
            }
            do {
                reply(.success(["enabled": try LoginItem.setEnabled(enabled)]))
            } catch {
                reply(.success(["enabled": LoginItem.isEnabled, "error": error.localizedDescription]))
            }

        case "hideWindow":
            controller.hide()
            reply(.success([:]))

        default:
            reply(.failure(BridgeError(message: "unknown action \"\(action.prefix(64))\"")))
        }
    }
}
