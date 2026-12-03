import AppKit

/// What the menu bar item asks the app to do.
@MainActor
protocol StatusBarActions: AnyObject {
    func showMainWindow()
    func chooseFilesToSend()
    func setReceiveMode(_ mode: String)
    func openDownloadsFolder()
    func stage(paths: [String])
    func quitApp()
}

/// The ChimeraLink menu bar item: template icon (with the number of waiting requests next to
/// it), menu, and a drop target for files.
@MainActor
final class StatusBarController: NSObject, NSMenuDelegate {
    private static let receiveModes: [(mode: String, title: String)] = [
        ("everyone", "Everyone"),
        ("trusted", "Trusted Devices Only"),
        ("off", "No One"),
    ]

    private weak var actions: StatusBarActions?
    private let statusItem: NSStatusItem
    private var receiveItems: [String: NSMenuItem] = [:]
    private var loginItem: NSMenuItem?
    private var look = StatusItemLook()

    /// The receive mode the menu shows (nil until the core has reported one).
    var receiveMode: String? { look.receiveMode }

    init(actions: StatusBarActions) {
        self.actions = actions
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        super.init()
        configureButton()
        statusItem.menu = buildMenu()
    }

    /// Updates the "Receive From" checkmarks (from `receive_mode` messages / the state).
    func setReceiveMode(_ mode: String) {
        guard Validate.receiveMode(mode) else { return }
        for (key, item) in receiveItems { item.state = key == mode ? .on : .off }
        update { $0.receiveMode = mode }
    }

    /// Shows how many incoming requests wait for an answer next to the icon (the core's
    /// `badge` message); 0 leaves the icon alone.
    func setPendingCount(_ count: Int) {
        update { $0.pendingCount = max(0, count) }
    }

    private func update(_ change: (inout StatusItemLook) -> Void) {
        var next = look
        change(&next)
        guard next != look else { return }
        look = next
        if let button = statusItem.button { look.apply(to: button) }
    }

    private func configureButton() {
        guard let button = statusItem.button else { return }
        let image = NSImage(named: "MenuBarIcon")
            ?? NSImage(systemSymbolName: StatusItemLook.fallbackSymbolName, accessibilityDescription: AppInfo.name)
        image?.isTemplate = true
        image?.size = NSSize(width: 18, height: 18)
        button.image = image
        look.apply(to: button)
        let dropView = StatusItemDropView(frame: button.bounds)
        dropView.autoresizingMask = [.width, .height]
        dropView.onDrop = { [weak self] paths in self?.actions?.stage(paths: paths) }
        button.addSubview(dropView)
    }

    private func buildMenu() -> NSMenu {
        let menu = NSMenu(title: AppInfo.name)
        menu.delegate = self
        menu.autoenablesItems = false
        menu.addItem(item("Open ChimeraLink", #selector(openApp)))
        menu.addItem(item("Send Files…", #selector(sendFiles)))
        menu.addItem(.separator())

        let receive = NSMenuItem(title: "Receive From", action: nil, keyEquivalent: "")
        let receiveMenu = NSMenu(title: "Receive From")
        receiveMenu.autoenablesItems = false
        for entry in Self.receiveModes {
            let modeItem = item(entry.title, #selector(chooseReceiveMode(_:)))
            modeItem.representedObject = entry.mode
            receiveItems[entry.mode] = modeItem
            receiveMenu.addItem(modeItem)
        }
        receive.submenu = receiveMenu
        menu.addItem(receive)

        menu.addItem(item("Open Downloads Folder", #selector(openDownloads)))
        let login = item("Open at Login", #selector(toggleOpenAtLogin))
        loginItem = login
        menu.addItem(login)
        menu.addItem(.separator())
        menu.addItem(item("Quit ChimeraLink", #selector(quit), key: "q"))
        return menu
    }

    private func item(_ title: String, _ action: Selector, key: String = "") -> NSMenuItem {
        let item = NSMenuItem(title: title, action: action, keyEquivalent: key)
        item.target = self
        return item
    }

    // MARK: NSMenuDelegate

    func menuNeedsUpdate(_ menu: NSMenu) {
        loginItem?.state = LoginItem.isEnabled ? .on : .off
    }

    // MARK: Actions

    @objc private func openApp() { actions?.showMainWindow() }

    @objc private func sendFiles() { actions?.chooseFilesToSend() }

    @objc private func chooseReceiveMode(_ sender: NSMenuItem) {
        guard let mode = sender.representedObject as? String else { return }
        setReceiveMode(mode)
        actions?.setReceiveMode(mode)
    }

    @objc private func openDownloads() { actions?.openDownloadsFolder() }

    @objc private func toggleOpenAtLogin() {
        do {
            try LoginItem.setEnabled(!LoginItem.isEnabled)
        } catch {
            ShellLog.info("cannot change open at login: \(error.localizedDescription)")
            let alert = NSAlert()
            alert.messageText = "ChimeraLink couldn’t change “Open at Login”"
            alert.informativeText = error.localizedDescription
            AppActivation.activate()
            alert.runModal()
        }
    }

    @objc private func quit() { actions?.quitApp() }
}

/// Transparent overlay on the status item button that accepts dropped files. Clicks pass
/// through to the button (`hitTest` returns nil); AppKit finds drag destinations by their
/// registered types, not through `hitTest`.
final class StatusItemDropView: NSView {
    var onDrop: (([String]) -> Void)?

    override init(frame frameRect: NSRect) {
        super.init(frame: frameRect)
        setUp()
    }

    required init?(coder: NSCoder) {
        super.init(coder: coder)
        setUp()
    }

    private func setUp() {
        registerForDraggedTypes([.fileURL])
        setAccessibilityElement(false)
    }

    override func hitTest(_ point: NSPoint) -> NSView? { nil }

    override func draggingEntered(_ sender: NSDraggingInfo) -> NSDragOperation { evaluate(sender) }

    override func draggingUpdated(_ sender: NSDraggingInfo) -> NSDragOperation { evaluate(sender) }

    override func draggingExited(_ sender: NSDraggingInfo?) { highlight(false) }

    override func performDragOperation(_ sender: NSDraggingInfo) -> Bool {
        highlight(false)
        let paths = FileURLs.paths(on: sender.draggingPasteboard)
        guard !paths.isEmpty else { return false }
        onDrop?(paths)
        return true
    }

    private func evaluate(_ sender: NSDraggingInfo) -> NSDragOperation {
        let accepted = FileURLs.hasFiles(on: sender.draggingPasteboard)
        highlight(accepted)
        return accepted ? .copy : []
    }

    private func highlight(_ on: Bool) {
        (superview as? NSButton)?.highlight(on)
    }
}
