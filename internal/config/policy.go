package config

import (
	"os"

	"chimeralink/internal/protocol"
)

// Policy adapts a Store to the transfer manager's receive policy (it implements
// transfer.Policy). All methods are cheap and safe for concurrent use.
type Policy struct {
	st *Store
}

// Policy returns the receive policy backed by st.
func (st *Store) Policy() *Policy { return &Policy{st: st} }

// DownloadDir returns the download folder, creating it (0755) when it is missing so
// a deleted Downloads folder never makes every transfer fail.
func (p *Policy) DownloadDir() string {
	dir := p.st.DownloadDir()
	_ = os.MkdirAll(dir, 0o755) // best effort: the receiver reports a clear error if it is unusable
	return dir
}

// ReceiveMode returns the current receive mode.
func (p *Policy) ReceiveMode() protocol.ReceiveMode { return p.st.ReceiveMode() }

// AutoAcceptTrusted reports whether trusted devices are accepted without asking.
func (p *Policy) AutoAcceptTrusted() bool { return p.st.AutoAcceptTrusted() }

// IsTrusted reports whether deviceID is trusted.
func (p *Policy) IsTrusted(deviceID string) bool { return p.st.IsTrusted(deviceID) }

// Trust marks dev as trusted (used when the user ticks "Always accept").
func (p *Policy) Trust(dev protocol.DeviceInfo) error {
	return p.st.Trust(TrustedDevice{ID: dev.ID, Name: dev.Name, Platform: dev.Platform})
}
