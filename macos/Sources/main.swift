// ChimeraLink for macOS: a menu bar + window app that runs the Go core
// (Contents/MacOS/chimeralink-core) and shows its web UI in a WKWebView. See docs/SPEC.md §5.
import AppKit

MainActor.assumeIsolated {
    let app = NSApplication.shared
    let delegate = AppDelegate()
    app.delegate = delegate
    app.run()
    _ = delegate  // keep the delegate alive for the lifetime of the run loop
}
