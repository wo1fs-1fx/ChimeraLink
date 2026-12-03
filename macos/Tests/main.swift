// Unit tests for the parts of the macOS shell that work without the app running.
// There is no Xcode project; macos/Tests/run-tests.sh builds them with swiftc, together
// with the source files they test, and runs them.
//
// Nothing here creates an NSApplication, opens a window or touches the real menu bar:
// buttons are standalone and never on screen.
import AppKit

/// Counts checks and failures (everything runs on the main thread).
@MainActor
enum Results {
    static var checks = 0
    static var failures = 0
}

@MainActor
func check(_ condition: Bool, _ message: String, line: Int = #line) {
    Results.checks += 1
    if !condition {
        Results.failures += 1
        print("FAIL line \(line): \(message)")
    }
}

/// Dock badge and menu bar wording.
@MainActor
func testPendingRequests() {
    check(PendingRequests.badge(0) == nil, "no badge when nothing is waiting")
    check(PendingRequests.badge(-2) == nil, "no badge for a negative count")
    check(PendingRequests.badge(1) == "1", "badge 1")
    check(PendingRequests.badge(99) == "99", "badge 99")
    check(PendingRequests.badge(100) == "99+", "badge stops at 99+")
    check(PendingRequests.summary(0) == nil, "no summary when nothing is waiting")
    check(PendingRequests.summary(1) == "1 request waiting", "singular summary")
    check(PendingRequests.summary(3) == "3 requests waiting", "plural summary")
    check(PendingRequests.summary(150) == "150 requests waiting", "summary keeps the exact count")
}

/// The menu bar item's count, tooltip and VoiceOver label.
@MainActor
func testStatusItemLook() {
    var look = StatusItemLook()
    check(look.title == "", "icon alone before anything is known")
    check(look.toolTip == "ChimeraLink", "plain tooltip before the receive mode is known")
    check(look.accessibilityLabel == "ChimeraLink", "plain VoiceOver label")

    look.receiveMode = "everyone"
    check(look.toolTip == "ChimeraLink — receiving from everyone", "everyone tooltip: \(look.toolTip)")
    look.receiveMode = "off"
    check(look.toolTip == "ChimeraLink — receiving off", "off tooltip: \(look.toolTip)")
    look.receiveMode = "trusted"
    check(look.toolTip == "ChimeraLink — receiving from trusted devices only", "trusted tooltip: \(look.toolTip)")

    look.pendingCount = 1
    check(look.title == " 1", "count next to the icon: \(look.title)")
    check(look.toolTip == "ChimeraLink — 1 request waiting", "waiting request wins over the mode: \(look.toolTip)")
    check(look.accessibilityLabel == "ChimeraLink, 1 request waiting", "VoiceOver hears the count: \(look.accessibilityLabel)")

    look.pendingCount = 3
    check(look.title == " 3" && look.toolTip == "ChimeraLink — 3 requests waiting"
          && look.accessibilityLabel == "ChimeraLink, 3 requests waiting", "plural look")

    look.pendingCount = 120
    check(look.title == " 99+", "title stops at 99+ like the Dock badge: \(look.title)")
    check(look.toolTip == "ChimeraLink — 120 requests waiting", "tooltip keeps the exact count")

    look.pendingCount = 0
    check(look.title == "", "count cleared at 0")
    check(look.toolTip == "ChimeraLink — receiving from trusted devices only", "mode tooltip back at 0")
    check(look.accessibilityLabel == "ChimeraLink", "plain VoiceOver label back at 0")
}

/// The core's `badge` message (SPEC §5) carries the count.
@MainActor
func testBadgeMessage() {
    let message = CoreMessage.parse(#"CHIMERALINK {"type":"badge","count":2}"#)
    check(message?.kind == .badge && message?.count == 2, "badge message parses")
    var look = StatusItemLook(receiveMode: "everyone")
    look.pendingCount = message?.count ?? 0
    check(look.title == " 2" && look.toolTip == "ChimeraLink — 2 requests waiting", "badge count shown on the menu bar item")
}

/// StatusItemLook.apply(to:) on a standalone status bar button.
@MainActor
func testApplyToButton() {
    let button = NSStatusBarButton(frame: .zero)
    let icon = NSImage(systemSymbolName: StatusItemLook.fallbackSymbolName, accessibilityDescription: nil)
    check(icon != nil, "the fallback menu bar symbol exists")
    icon?.isTemplate = true
    button.image = icon

    var look = StatusItemLook(receiveMode: "everyone")
    look.apply(to: button)
    check(button.title == "" && button.imagePosition == .imageOnly, "icon alone with nothing waiting")
    check(button.toolTip == "ChimeraLink — receiving from everyone", "button tooltip: \(button.toolTip ?? "nil")")
    check(button.accessibilityLabel() == "ChimeraLink", "button VoiceOver label")

    look.pendingCount = 4
    look.apply(to: button)
    check(button.title == " 4", "button shows the count: \(button.title)")
    check(button.imagePosition == .imageLeft, "count to the right of the icon")
    check(button.image === icon, "template icon kept")
    check(button.toolTip == "ChimeraLink — 4 requests waiting", "button tooltip with requests: \(button.toolTip ?? "nil")")
    check(button.accessibilityLabel() == "ChimeraLink, 4 requests waiting", "button VoiceOver label with requests")

    look.pendingCount = 0
    look.apply(to: button)
    check(button.title == "" && button.imagePosition == .imageOnly, "count cleared at 0")
    check(button.toolTip == "ChimeraLink — receiving from everyone", "tooltip back to the receive mode")
    check(button.accessibilityLabel() == "ChimeraLink", "VoiceOver label back at 0")
}

/// The shell's Chimera look: dark only, on Chimera's graphite.
@MainActor
func testTheme() {
    let srgb = Theme.graphite.usingColorSpace(.sRGB)
    let rgb = srgb.map { [$0.redComponent, $0.greenComponent, $0.blueComponent].map { Int(($0 * 255).rounded()) } }
    check(rgb == [0x1B, 0x1E, 0x21], "graphite is #1b1e21: \(rgb ?? [])")
    check(Theme.graphite.alphaComponent == 1, "graphite is opaque")
    check(Theme.appearanceName == .darkAqua, "dark only")
    check(Theme.appearance?.name == .darkAqua, "the Dark Aqua appearance exists")
    let match = Theme.appearance?.bestMatch(from: [.aqua, .darkAqua])
    check(match == .darkAqua, "views under the theme resolve to dark: \(match?.rawValue ?? "nil")")
}

/// The bundled menu bar glyph: a template-ready black + alpha image, 18 pt at 1x and 2x.
@MainActor
func testMenuBarIconFiles() {
    let resources = URL(fileURLWithPath: CommandLine.arguments.count > 1 ? CommandLine.arguments[1] : "macos/Resources")
    for (name, px) in [("MenuBarIcon.png", 18), ("MenuBarIcon@2x.png", 36)] {
        let url = resources.appendingPathComponent(name)
        guard let rep = NSBitmapImageRep(data: (try? Data(contentsOf: url)) ?? Data()) else {
            check(false, "\(name) is a readable image at \(url.path)")
            continue
        }
        check(rep.pixelsWide == px && rep.pixelsHigh == px, "\(name) is \(px) px: \(rep.pixelsWide)x\(rep.pixelsHigh)")
        check(rep.hasAlpha, "\(name) has alpha")
        var opaque = 0, coloured = 0
        for y in 0..<rep.pixelsHigh {
            for x in 0..<rep.pixelsWide {
                guard let c = rep.colorAt(x: x, y: y), c.alphaComponent > 0.01 else { continue }
                opaque += 1
                if let s = c.usingColorSpace(.sRGB), s.redComponent + s.greenComponent + s.blueComponent > 0.01 { coloured += 1 }
            }
        }
        check(opaque > px * px / 8, "\(name) draws the mark (\(opaque) pixels)")
        check(coloured == 0, "\(name) is black + alpha only, as a template image must be (\(coloured) coloured pixels)")
    }
}

let failures = MainActor.assumeIsolated { () -> Int in
    testTheme()
    testMenuBarIconFiles()
    testPendingRequests()
    testStatusItemLook()
    testBadgeMessage()
    testApplyToButton()
    print("\(Results.checks) checks, \(Results.failures) failures")
    return Results.failures
}
exit(failures == 0 ? 0 : 1)
