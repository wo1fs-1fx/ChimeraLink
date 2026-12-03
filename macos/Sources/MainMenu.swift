import AppKit

/// Builds the main menu programmatically (there is no nib). The Edit menu is required for
/// ⌘X / ⌘C / ⌘V / ⌘A / ⌘Z to reach text fields inside the WKWebView.
@MainActor
enum MainMenu {
    static func build(for delegate: AppDelegate) -> NSMenu {
        let main = NSMenu(title: "Main Menu")
        main.addItem(submenu(appMenu(delegate)))
        main.addItem(submenu(fileMenu(delegate)))
        main.addItem(submenu(editMenu()))
        let window = windowMenu()
        main.addItem(submenu(window))
        NSApp.windowsMenu = window
        return main
    }

    private static func appMenu(_ delegate: AppDelegate) -> NSMenu {
        let menu = NSMenu(title: AppInfo.name)
        menu.addItem(item("About ChimeraLink", #selector(AppDelegate.showAbout(_:)), target: delegate))
        menu.addItem(.separator())
        menu.addItem(item("Settings…", #selector(AppDelegate.openSettings(_:)), key: ",", target: delegate))
        menu.addItem(.separator())
        let services = NSMenuItem(title: "Services", action: nil, keyEquivalent: "")
        let servicesMenu = NSMenu(title: "Services")
        services.submenu = servicesMenu
        NSApp.servicesMenu = servicesMenu
        menu.addItem(services)
        menu.addItem(.separator())
        menu.addItem(item("Hide ChimeraLink", #selector(NSApplication.hide(_:)), key: "h"))
        menu.addItem(item("Hide Others", #selector(NSApplication.hideOtherApplications(_:)), key: "h",
                          modifiers: [.command, .option]))
        menu.addItem(item("Show All", #selector(NSApplication.unhideAllApplications(_:))))
        menu.addItem(.separator())
        menu.addItem(item("Quit ChimeraLink", #selector(NSApplication.terminate(_:)), key: "q"))
        return menu
    }

    private static func fileMenu(_ delegate: AppDelegate) -> NSMenu {
        let menu = NSMenu(title: "File")
        menu.addItem(item("Send Files…", #selector(AppDelegate.sendFiles(_:)), key: "o", target: delegate))
        menu.addItem(.separator())
        menu.addItem(item("Close Window", #selector(NSWindow.performClose(_:)), key: "w"))
        return menu
    }

    private static func editMenu() -> NSMenu {
        let menu = NSMenu(title: "Edit")
        menu.addItem(item("Undo", Selector(("undo:")), key: "z"))
        menu.addItem(item("Redo", Selector(("redo:")), key: "z", modifiers: [.command, .shift]))
        menu.addItem(.separator())
        menu.addItem(item("Cut", #selector(NSText.cut(_:)), key: "x"))
        menu.addItem(item("Copy", #selector(NSText.copy(_:)), key: "c"))
        menu.addItem(item("Paste", #selector(NSText.paste(_:)), key: "v"))
        menu.addItem(item("Select All", #selector(NSText.selectAll(_:)), key: "a"))
        return menu
    }

    private static func windowMenu() -> NSMenu {
        let menu = NSMenu(title: "Window")
        menu.addItem(item("Minimize", #selector(NSWindow.performMiniaturize(_:)), key: "m"))
        menu.addItem(item("Zoom", #selector(NSWindow.performZoom(_:))))
        menu.addItem(.separator())
        menu.addItem(item("Bring All to Front", #selector(NSApplication.arrangeInFront(_:))))
        return menu
    }

    private static func submenu(_ menu: NSMenu) -> NSMenuItem {
        let item = NSMenuItem(title: menu.title, action: nil, keyEquivalent: "")
        item.submenu = menu
        return item
    }

    private static func item(_ title: String, _ action: Selector, key: String = "",
                             modifiers: NSEvent.ModifierFlags = .command, target: AnyObject? = nil) -> NSMenuItem {
        let item = NSMenuItem(title: title, action: action, keyEquivalent: key)
        item.keyEquivalentModifierMask = modifiers
        item.target = target
        return item
    }
}
