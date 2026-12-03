package app

import (
	"chimeralink/internal/protocol"
	"chimeralink/internal/tray"
)

// systemTray is the companion's tray: a thin wrapper over internal/tray. The
// companion's own tooltip ("not connected", "2 requests waiting", …) is shown with
// tray.SetStatus, which takes precedence over the receive-mode / busy tooltip, survives
// SetReceiveMode/SetBusy refreshes and may be set before the icon appears.
type systemTray struct{}

func (*systemTray) Run(cb tray.Callbacks, mode protocol.ReceiveMode) { tray.Run(cb, mode) }

func (*systemTray) SetReceiveMode(mode protocol.ReceiveMode) { tray.SetReceiveMode(mode) }

func (*systemTray) SetBusy(busy bool) { tray.SetBusy(busy) }

func (*systemTray) SetStatus(tooltip string) { tray.SetStatus(tooltip) }

func (*systemTray) Quit() { tray.Quit() }
