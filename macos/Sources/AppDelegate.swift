import AppKit

/// Owns the app's pieces — core process, window, menu bar item, notifications — and
/// routes between them. Everything here runs on the main thread.
@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    private var core: CoreProcess?
    private var api: CoreAPI?
    private var endpoint: CoreEndpoint?
    private var windowController: MainWindowController?
    private var statusBar: StatusBarController?
    private let notifications = NotificationController()
    private var activity: NSObjectProtocol?
    private var pendingCalls: [(CoreAPI) -> Void] = []
    private var showWindowWhenReady = false
    private var isTerminating = false
    private var quitRequested = false
    private var signalSources: [DispatchSourceSignal] = []

    private static let maxPendingCalls = 100

    // MARK: - Launch & quit

    func applicationWillFinishLaunching(_ notification: Notification) {
        ShellLog.info("ChimeraLink \(AppInfo.version) starting: pid \(getpid()), macOS \(ProcessInfo.processInfo.operatingSystemVersionString)")
        // Dark only, like Chimera: set before any window, alert or panel exists.
        NSApp.appearance = Theme.appearance
        NSApp.mainMenu = MainMenu.build(for: self)
        installSignalHandlers()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        // App Nap would throttle the shell (and with it the core) while transfers run.
        activity = ProcessInfo.processInfo.beginActivity(
            options: .userInitiatedAllowingIdleSystemSleep,
            reason: "ChimeraLink receives files from nearby devices")
        if Self.launchedAsLoginItem() || CommandLine.arguments.contains("--background") {
            ShellLog.info("started hidden (login item)")
            if windowController?.window?.isVisible != true { NSApp.setActivationPolicy(.accessory) }
        } else {
            showWindowWhenReady = true
        }
        statusBar = StatusBarController(actions: self)
        notifications.actions = self
        notifications.start()
        startCore()
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        showMainWindow()
        return false
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool { false }

    func applicationSupportsSecureRestorableState(_ app: NSApplication) -> Bool { true }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        if isTerminating { return .terminateLater }  // the first request is still stopping the core
        isTerminating = true
        guard let core, core.isRunning else { return .terminateNow }
        core.stop { NSApp.reply(toApplicationShouldTerminate: true) }
        return .terminateLater
    }

    func applicationWillTerminate(_ notification: Notification) {
        core?.terminateImmediately()  // normally already gone; makes sure it never lingers
        if let activity { ProcessInfo.processInfo.endActivity(activity) }
        ShellLog.info("ChimeraLink shell exiting")
        ShellLog.flush()
    }

    /// Files dropped on the Dock icon / "Open With" / `open -b engineering.chimera.link files`,
    /// and chimeralink:// URLs.
    func application(_ application: NSApplication, open urls: [URL]) {
        var files: [String] = []
        for url in urls {
            if url.isFileURL {
                if let path = FileURLs.path(of: url) { files.append(path) }
                continue
            }
            switch URLAction(url: url) {
            case .show?:
                showMainWindow()
            case .reveal(let id)?:
                if let path = APIPath.transfer(id, "reveal") { postToCore(path, [:]) }
            case nil:
                ShellLog.info("ignoring unsupported URL (scheme \(url.scheme ?? "none"))")
            }
        }
        if !files.isEmpty { stage(paths: files) }
    }

    /// SIGTERM / SIGINT quit gracefully (stopping the core) instead of dying instantly.
    private func installSignalHandlers() {
        for sig in [SIGTERM, SIGINT] {
            // A no-op C handler (unlike SIG_IGN) is reset to the default in child processes.
            signal(sig) { _ in }
            let source = DispatchSource.makeSignalSource(signal: sig, queue: .main)
            source.setEventHandler { [weak self] in
                ShellLog.info("received signal \(sig); quitting")
                self?.quitApp()
            }
            source.resume()
            signalSources.append(source)
        }
        signal(SIGPIPE) { _ in }
    }

    /// True when macOS launched the app as a login item (start hidden in that case).
    private static func launchedAsLoginItem() -> Bool {
        guard let event = NSAppleEventManager.shared().currentAppleEvent else { return false }
        let openApplication: AEEventID = 0x6F61_7070  // 'oapp'
        let propData: AEKeyword = 0x7072_6474  // keyAEPropData 'prdt'
        let launchedAsLogInItem: OSType = 0x6C67_6974  // keyAELaunchedAsLogInItem 'lgit'
        return event.eventID == openApplication
            && event.paramDescriptor(forKeyword: propData)?.enumCodeValue == launchedAsLogInItem
    }

    // MARK: - Core

    private func startCore() {
        guard let executable = Bundle.main.url(forAuxiliaryExecutable: "chimeralink-core") else {
            ShellLog.info("chimeralink-core is missing from \(Bundle.main.bundlePath)")
            AppActivation.activate()
            let alert = NSAlert()
            alert.alertStyle = .critical
            alert.messageText = "ChimeraLink is damaged"
            alert.informativeText = "Its background service (chimeralink-core) is missing. Please download and install ChimeraLink again."
            alert.runModal()
            NSApp.terminate(nil)
            return
        }
        let core = CoreProcess(executableURL: executable)
        core.delegate = self
        self.core = core
        core.start()
    }

    private func handleReady(_ message: CoreMessage) {
        guard let endpoint = CoreEndpoint(message) else {
            ShellLog.info("ignoring invalid ready message")
            return
        }
        self.endpoint = endpoint
        let api = CoreAPI(endpoint: endpoint)
        self.api = api
        ShellLog.info("core ready on 127.0.0.1:\(endpoint.port)")
        windowController?.load(endpoint.uiURL, port: endpoint.port)
        refreshReceiveMode(using: api)
        let calls = pendingCalls
        pendingCalls.removeAll()
        calls.forEach { $0(api) }
        if showWindowWhenReady {
            showWindowWhenReady = false
            showMainWindow()
        }
    }

    /// Runs `call` now if the core is ready, else once it is.
    private func withCore(_ call: @escaping (CoreAPI) -> Void) {
        if let api {
            call(api)
            return
        }
        if pendingCalls.count >= Self.maxPendingCalls { pendingCalls.removeFirst() }
        pendingCalls.append(call)
    }

    private func refreshReceiveMode(using api: CoreAPI) {
        api.get(APIPath.state) { [weak self] result in
            guard case .success(let object) = result,
                  let state = object as? [String: Any],
                  let settings = state["settings"] as? [String: Any],
                  let mode = settings["receive_mode"] as? String else { return }
            self?.statusBar?.setReceiveMode(mode)
        }
    }

    /// Shows how many incoming requests wait for an answer (the core's `badge` message) on
    /// the Dock icon and next to the menu bar icon. The Dock icon is only there while the
    /// window is open; the menu bar item always is.
    private func setBadge(_ count: Int) {
        NSApp.dockTile.badgeLabel = PendingRequests.badge(count)
        statusBar?.setPendingCount(count)
        if count <= 0 { notifications.clearRequestPrompts() }
    }

    // MARK: - Window

    private func ensureWindowController() -> MainWindowController {
        if let windowController { return windowController }
        let controller = MainWindowController(host: self)
        windowController = controller
        if let endpoint { controller.load(endpoint.uiURL, port: endpoint.port) }
        return controller
    }

    // MARK: - Menu actions

    @objc func showAbout(_ sender: Any?) {
        AppActivation.activate()
        let credits = NSAttributedString(
            string: "Send files, folders, text and links between your Mac, Windows and Linux computers on the same network.",
            attributes: [.font: NSFont.systemFont(ofSize: NSFont.smallSystemFontSize),
                         .foregroundColor: NSColor.secondaryLabelColor])
        NSApp.orderFrontStandardAboutPanel(options: [.applicationName: AppInfo.name, .credits: credits])
    }

    @objc func openSettings(_ sender: Any?) {
        showMainWindow()
        windowController?.runScript("window.chimeralinkUI?.openSettings()")
    }

    @objc func sendFiles(_ sender: Any?) {
        chooseFilesToSend()
    }
}

// MARK: - CoreProcessDelegate

extension AppDelegate: CoreProcessDelegate {
    func core(_ core: CoreProcess, didSend message: CoreMessage) {
        switch message.kind {
        case .ready?:
            handleReady(message)
        case .show?:
            showMainWindow()
        case .notify?:
            notifications.post(title: message.title ?? AppInfo.name, body: message.body ?? "",
                               transferID: message.transferID, category: message.category ?? "")
        case .badge?:
            setBadge(message.count ?? 0)
        case .receiveMode?:
            if let mode = message.mode { statusBar?.setReceiveMode(mode) }
        case .quit?:
            quitApp()
        case nil:
            ShellLog.info("ignoring unknown core message type \"\(message.type.prefix(32))\"")
        }
    }

    func coreDidStop(_ core: CoreProcess, willRestart: Bool) {
        api = nil  // calls queue up until the next ready message
        endpoint = nil
        setBadge(0)  // pending requests died with the core
    }

    func coreDidFinish(_ core: CoreProcess) {
        ShellLog.info("core finished; quitting")
        quitApp()
    }

    func coreDidGiveUp(_ core: CoreProcess) {
        // A modal alert spins a nested run loop: show it from the run loop, not from inside
        // the main-queue block that delivered this callback (see `outsideDispatchBlock`).
        outsideDispatchBlock { [weak self] in self?.showGiveUpAlert(core) }
    }

    private func showGiveUpAlert(_ core: CoreProcess) {
        ShellLog.flush()
        AppActivation.activate()
        let alert = NSAlert()
        alert.alertStyle = .critical
        alert.messageText = "ChimeraLink stopped working"
        alert.informativeText = "Its background service quit unexpectedly several times in a row. Details are in the log file:\n\(ShellLog.fileURL.path)"
        alert.addButton(withTitle: "Quit")
        alert.addButton(withTitle: "Try Again")
        alert.addButton(withTitle: "Show Log")
        switch alert.runModal() {
        case .alertSecondButtonReturn:
            core.restartAfterGivingUp()
        case .alertThirdButtonReturn:
            NSWorkspace.shared.activateFileViewerSelecting([ShellLog.fileURL])
            quitApp()
        default:
            quitApp()
        }
    }
}

// MARK: - Actions shared by the window, menu bar item and notifications

extension AppDelegate: MainWindowHost, StatusBarActions, NotificationActions {
    func showMainWindow() {
        guard !isTerminating else { return }
        let controller = ensureWindowController()
        NSApp.setActivationPolicy(.regular)
        controller.present()
        AppActivation.activate()
    }

    func mainWindowDidClose() {
        guard !isTerminating else { return }
        NSApp.setActivationPolicy(.accessory)
    }

    func chooseFilesToSend() {
        let window = windowController?.window
        FilePanels.choose(FilePanels.send, attachedTo: window?.isVisible == true ? window : nil) { [weak self] urls in
            self?.stage(paths: FileURLs.paths(of: urls))
        }
    }

    /// Stages items in the core (POST /api/local/stage) and shows the window, where the
    /// user picks the device to send them to.
    func stage(paths: [String]) {
        let paths = paths.filter { !$0.isEmpty }
        guard !paths.isEmpty else { return }
        ShellLog.info("staging \(paths.count) item(s)")
        postToCore(APIPath.stage, ["paths": paths])
        showMainWindow()
    }

    func setReceiveMode(_ mode: String) {
        guard Validate.receiveMode(mode) else { return }
        withCore { $0.patch(APIPath.settings, ["receive_mode": mode]) }
    }

    func openDownloadsFolder() {
        postToCore(APIPath.openDownloadDir, [:])
    }

    func postToCore(_ path: String, _ json: [String: Any]) {
        withCore { $0.post(path, json) }
    }

    /// Quits the app (stopping the core first, see `applicationShouldTerminate`).
    func quitApp() {
        guard !isTerminating, !quitRequested else { return }
        quitRequested = true
        // While the core stops, AppKit waits in a nested run loop that must be able to run
        // main-queue work (the core's exit notification), so never terminate from inside
        // a main-queue block — signal handlers and core messages arrive in one.
        outsideDispatchBlock { NSApp.terminate(nil) }
    }

    /// Runs `work` from the main run loop instead of from the main-queue block that is
    /// currently executing. GCD never starts a main-queue block while another one is
    /// still running, so anything that spins a nested run loop and then waits for
    /// main-queue work (NSApp.terminate with .terminateLater, modal alerts) must not be
    /// called from inside such a block.
    private func outsideDispatchBlock(_ work: @escaping @MainActor @Sendable () -> Void) {
        RunLoop.main.perform(inModes: [.common]) {
            MainActor.assumeIsolated { work() }
        }
    }
}
