//go:build !windows && !linux

package tray

// On macOS (and other systems) there is no tray icon: the Swift shell owns the menu
// bar item. Run only blocks until Quit.

func supported() bool { return false }

func runNative(Callbacks) {}

func refresh() {}
