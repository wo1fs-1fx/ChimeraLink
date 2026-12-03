import AppKit
@preconcurrency import WebKit

/// What the main window needs from the app.
@MainActor
protocol MainWindowHost: AnyObject {
    /// The window was closed (it is only hidden): drop back to a menu-bar-only app.
    func mainWindowDidClose()
}

/// The ChimeraLink window: a WKWebView showing the core's UI from http://127.0.0.1:<port>/.
/// Closing the window only hides it; the page stays loaded for the next time.
@MainActor
final class MainWindowController: NSWindowController, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate {
    weak var host: MainWindowHost?
    let webView: ChimeraLinkWebView
    private let spinner = NSProgressIndicator()
    private let dragStrip = TitlebarDragView()
    private var bridge: ScriptBridge?
    private var appURL: URL?
    private(set) var appPort = 0
    private var pageReady = false
    private var hasShownContent = false
    private var pendingScripts: [String] = []
    private var retryWork: DispatchWorkItem?
    private var retries = 0

    init(host: MainWindowHost) {
        let config = WKWebViewConfiguration()
        config.applicationNameForUserAgent = "ChimeraLink/\(AppInfo.version)"
        config.preferences.javaScriptCanOpenWindowsAutomatically = false
        let frame = NSRect(x: 0, y: 0, width: 1000, height: 720)
        webView = ChimeraLinkWebView(frame: frame, configuration: config)
        let window = NSWindow(contentRect: frame,
                              styleMask: [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView],
                              backing: .buffered, defer: false)
        super.init(window: window)
        self.host = host
        configure(window)
        configureWebView()
    }

    required init?(coder: NSCoder) { nil }

    // MARK: Public

    /// Loads the UI at `url` (from the core's ready message) unless it is already shown.
    func load(_ url: URL, port: Int) {
        if url == appURL && (pageReady || webView.isLoading) { return }
        appURL = url
        appPort = port
        pageReady = false
        retries = 0
        retryWork?.cancel()
        if !hasShownContent { spinner.startAnimation(nil) }
        webView.load(URLRequest(url: url))
    }

    /// Shows the window in front (de-miniaturising it if needed).
    func present() {
        guard let window else { return }
        if window.isMiniaturized { window.deminiaturize(nil) }
        if !hasShownContent && appURL == nil { spinner.startAnimation(nil) }
        window.makeKeyAndOrderFront(nil)
        window.orderFrontRegardless()
    }

    /// Hides the window (same as closing it).
    func hide() {
        window?.close()
    }

    /// Runs `script` in the page, after it has finished loading if necessary. Errors
    /// (e.g. the UI does not define the hook) are ignored.
    func runScript(_ script: String) {
        guard pageReady else {
            pendingScripts.append(script)
            return
        }
        webView.evaluateJavaScript("try { \(script) } catch (e) {}; true") { _, error in
            if let error { ShellLog.info("UI script failed: \(error.localizedDescription)") }
        }
    }

    /// Whether a bridge message comes from the ChimeraLink UI itself (main frame, local origin).
    func isTrusted(_ frame: WKFrameInfo) -> Bool {
        let origin = frame.securityOrigin
        return frame.isMainFrame && appPort != 0 && origin.protocol == "http"
            && origin.host == "127.0.0.1" && origin.port == appPort
    }

    // MARK: Setup

    private func configure(_ window: NSWindow) {
        window.title = AppInfo.name
        window.titleVisibility = .hidden
        window.titlebarAppearsTransparent = true
        window.isReleasedWhenClosed = false
        window.isRestorable = false  // the core decides what to show; nothing to restore
        window.contentMinSize = NSSize(width: 760, height: 540)
        window.tabbingMode = .disallowed
        window.collectionBehavior.insert(.fullScreenPrimary)
        // Chimera's dark look; graphite wherever the page has not drawn yet (no white flash).
        window.appearance = Theme.appearance
        window.backgroundColor = Theme.graphite
        window.delegate = self

        let container = NSView(frame: NSRect(origin: .zero, size: window.contentRect(forFrameRect: window.frame).size))
        webView.frame = container.bounds
        webView.autoresizingMask = [.width, .height]
        container.addSubview(webView)

        // The page reaches under the transparent title bar; this strip keeps the window
        // draggable there (the UI leaves the top 28 px free for the traffic lights).
        dragStrip.frame = NSRect(x: 0, y: container.bounds.height - TitlebarDragView.height,
                                 width: container.bounds.width, height: TitlebarDragView.height)
        dragStrip.autoresizingMask = [.width, .minYMargin]
        container.addSubview(dragStrip)

        spinner.style = .spinning
        spinner.controlSize = .regular
        spinner.isDisplayedWhenStopped = false
        spinner.sizeToFit()
        spinner.frame.origin = NSPoint(x: (container.bounds.width - spinner.frame.width) / 2,
                                       y: (container.bounds.height - spinner.frame.height) / 2)
        spinner.autoresizingMask = [.minXMargin, .maxXMargin, .minYMargin, .maxYMargin]
        container.addSubview(spinner)

        window.contentView = container
        window.center()
        window.setFrameAutosaveName("ChimeraLinkMain")  // restores the saved frame, if any
    }

    private func configureWebView() {
        let bridge = ScriptBridge(controller: self)
        self.bridge = bridge
        webView.configuration.userContentController.addScriptMessageHandler(bridge, contentWorld: .page, name: "chimeralink")
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.allowsBackForwardNavigationGestures = false
        webView.allowsMagnification = false
        webView.underPageBackgroundColor = Theme.graphite
        webView.alphaValue = 0  // revealed after the first load, avoiding a white flash
        if #available(macOS 13.3, *), AppInfo.isDebug {
            webView.isInspectable = true
        }
    }

    private func revealContent() {
        guard !hasShownContent else { return }
        hasShownContent = true
        spinner.stopAnimation(nil)
        NSAnimationContext.runAnimationGroup { context in
            context.duration = 0.15
            webView.animator().alphaValue = 1
        }
    }

    private func isAppURL(_ url: URL) -> Bool {
        appPort != 0 && CoreEndpoint.isLocalUI(url, port: appPort)
    }

    // MARK: NSWindowDelegate

    func windowWillClose(_ notification: Notification) {
        host?.mainWindowDidClose()
    }

    func windowWillEnterFullScreen(_ notification: Notification) {
        dragStrip.isHidden = true
    }

    func windowDidExitFullScreen(_ notification: Notification) {
        dragStrip.isHidden = false
    }

    // MARK: WKNavigationDelegate

    func webView(_ webView: WKWebView, decidePolicyFor navigationAction: WKNavigationAction,
                 decisionHandler: @escaping @MainActor (WKNavigationActionPolicy) -> Void) {
        guard let url = navigationAction.request.url else {
            decisionHandler(.cancel)
            return
        }
        if isAppURL(url) || url.absoluteString == "about:blank" || url.absoluteString == "about:srcdoc" {
            decisionHandler(.allow)
            return
        }
        decisionHandler(.cancel)
        // Links to the outside world open in the default browser, never in the app window.
        let mainFrame = navigationAction.targetFrame?.isMainFrame ?? true
        if mainFrame && ExternalURL.isOpenable(url) {
            NSWorkspace.shared.open(url)
        }
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        guard let url = webView.url, isAppURL(url) else { return }
        pageReady = true
        retries = 0
        revealContent()
        let scripts = pendingScripts
        pendingScripts.removeAll()
        for script in scripts { runScript(script) }
    }

    func webView(_ webView: WKWebView, didFailProvisionalNavigation navigation: WKNavigation!, withError error: Error) {
        handleLoadFailure(error)
    }

    func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
        handleLoadFailure(error)
    }

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        ShellLog.info("web content process ended; reloading the UI")
        pageReady = false
        // Graphite and the spinner, not an empty white page, until the reload has drawn.
        hasShownContent = false
        webView.alphaValue = 0
        spinner.startAnimation(nil)
        if let url = appURL { webView.load(URLRequest(url: url)) }
    }

    /// Retries loading the UI (the core may be restarting) once a second, up to a minute.
    private func handleLoadFailure(_ error: Error) {
        let ns = error as NSError
        if ns.domain == NSURLErrorDomain && ns.code == NSURLErrorCancelled { return }  // superseded
        if ns.domain == "WebKitErrorDomain" && ns.code == 102 { return }  // cancelled by our policy
        ShellLog.info("UI failed to load: \(error.localizedDescription)")
        guard let url = appURL, retries < 60 else { return }
        retries += 1
        retryWork?.cancel()
        let work = DispatchWorkItem { [weak self] in
            guard let self, self.appURL == url, !self.pageReady else { return }
            self.webView.load(URLRequest(url: url))
        }
        retryWork = work
        DispatchQueue.main.asyncAfter(deadline: .now() + 1, execute: work)
    }

    // MARK: WKUIDelegate

    func webView(_ webView: WKWebView, createWebViewWith configuration: WKWebViewConfiguration,
                 for navigationAction: WKNavigationAction, windowFeatures: WKWindowFeatures) -> WKWebView? {
        // target=_blank / window.open: open externally, never inside ChimeraLink.
        if let url = navigationAction.request.url, ExternalURL.isOpenable(url) {
            NSWorkspace.shared.open(url)
        }
        return nil
    }

    func webView(_ webView: WKWebView, runOpenPanelWith parameters: WKOpenPanelParameters,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor ([URL]?) -> Void) {
        let options = FilePanels.Options(files: true, directories: parameters.allowsDirectories,
                                         multiple: parameters.allowsMultipleSelection)
        FilePanels.choose(options, attachedTo: window) { urls in
            completionHandler(urls.isEmpty ? nil : urls)
        }
    }

    func webView(_ webView: WKWebView, runJavaScriptAlertPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor () -> Void) {
        let alert = Self.alert(message)
        alert.addButton(withTitle: "OK")
        present(alert) { _ in completionHandler() }
    }

    func webView(_ webView: WKWebView, runJavaScriptConfirmPanelWithMessage message: String,
                 initiatedByFrame frame: WKFrameInfo, completionHandler: @escaping @MainActor (Bool) -> Void) {
        let alert = Self.alert(message)
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Cancel")
        present(alert) { completionHandler($0 == .alertFirstButtonReturn) }
    }

    func webView(_ webView: WKWebView, runJavaScriptTextInputPanelWithPrompt prompt: String,
                 defaultText: String?, initiatedByFrame frame: WKFrameInfo,
                 completionHandler: @escaping @MainActor (String?) -> Void) {
        let alert = Self.alert(prompt)
        let field = NSTextField(string: defaultText ?? "")
        field.frame = NSRect(x: 0, y: 0, width: 280, height: 24)
        alert.accessoryView = field
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Cancel")
        alert.window.initialFirstResponder = field
        present(alert) { completionHandler($0 == .alertFirstButtonReturn ? field.stringValue : nil) }
    }

    private static func alert(_ message: String) -> NSAlert {
        let alert = NSAlert()
        alert.messageText = String(message.prefix(1000))
        return alert
    }

    /// Shows a page dialog as a sheet. A hidden window or one that already shows a sheet
    /// cannot host it, so the dialog is answered with its cancel value instead.
    private func present(_ alert: NSAlert, completion: @escaping (NSApplication.ModalResponse) -> Void) {
        guard let window, window.isVisible, window.attachedSheet == nil else {
            ShellLog.info("dismissed a page dialog because the window cannot show it")
            completion(.cancel)
            return
        }
        alert.beginSheetModal(for: window, completionHandler: completion)
    }
}

/// The web view. It remembers the file paths of the latest native drag so the UI can ask
/// for them (`takeDroppedPaths`) after it receives the matching DOM drop event — the DOM
/// only exposes file contents, not paths.
final class ChimeraLinkWebView: WKWebView {
    private var droppedPaths: [String] = []

    override init(frame: CGRect, configuration: WKWebViewConfiguration) {
        super.init(frame: frame, configuration: configuration)
        registerForDraggedTypes(Array(Set(registeredDraggedTypes + [.fileURL])))
    }

    required init?(coder: NSCoder) {
        super.init(coder: coder)
    }

    /// Returns the paths captured from the most recent drag and forgets them.
    func takeDroppedPaths() -> [String] {
        defer { droppedPaths.removeAll() }
        return droppedPaths
    }

    // Paths are captured before calling super so WebKit still delivers the DOM events
    // (with their drop location) to the page.
    override func draggingEntered(_ sender: NSDraggingInfo) -> NSDragOperation {
        droppedPaths = FileURLs.paths(on: sender.draggingPasteboard)
        return super.draggingEntered(sender)
    }

    override func performDragOperation(_ sender: NSDraggingInfo) -> Bool {
        let paths = FileURLs.paths(on: sender.draggingPasteboard)
        if !paths.isEmpty { droppedPaths = paths }
        return super.performDragOperation(sender)
    }
}

/// Invisible strip along the top of the window content that moves the window when
/// dragged and zooms / minimises it on double-click (following the user's Dock setting).
final class TitlebarDragView: NSView {
    static let height: CGFloat = 28

    override func mouseDown(with event: NSEvent) {
        guard let window else { return }
        if event.clickCount == 2 {
            switch UserDefaults.standard.string(forKey: "AppleActionOnDoubleClick") {
            case "Minimize"?: window.performMiniaturize(nil)
            case "None"?: break
            default: window.performZoom(nil)
            }
            return
        }
        window.performDrag(with: event)
    }

    override func acceptsFirstMouse(for event: NSEvent?) -> Bool { true }
}
