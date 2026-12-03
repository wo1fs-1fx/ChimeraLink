package app

import (
	"crypto/tls"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"chimeralink/internal/identity"
)

// identityFileName is the identity package's file in the config directory.
const identityFileName = "identity.pem"

// maxIdentityFile matches the identity package's limit; larger files are corrupt.
const maxIdentityFile = 1 << 20

// ephemeralIdentity loads this device's identity for an ephemeral CLI core without
// changing the config directory: a valid identity.pem is only read; a corrupt or
// unreadable one is left alone (the next full core repairs it) and this command uses
// a temporary identity. On the very first use of the directory the identity is
// created, so the device keeps one ID even when only the CLI is used — unless a full
// core holds the core lock (it is starting and creates the identity itself).
func (a *App) ephemeralIdentity() (*identity.Identity, error) {
	path := filepath.Join(a.dir, identityFileName)
	data, err := readFileLimited(path, maxIdentityFile)
	switch {
	case err == nil && validIdentityPEM(data):
		return identity.LoadOrCreate(a.dir) // parses the existing file, writes nothing
	case err == nil:
		a.logf("%s is damaged; using a temporary identity for this command", path)
	case errors.Is(err, fs.ErrNotExist):
		id, cerr := a.createIdentityIfIdle()
		if cerr == nil {
			return id, nil
		}
		a.logf("not creating %s now (%v); using a temporary identity for this command", path, cerr)
	default:
		a.logf("reading %s: %v; using a temporary identity for this command", path, err)
	}
	return temporaryIdentity()
}

// createIdentityIfIdle creates the identity of a config directory that has none,
// holding the core lock for that moment so a full core starting at the same time
// cannot create a different one.
func (a *App) createIdentityIfIdle() (*identity.Identity, error) {
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := TryLockFile(coreLockPath(a.dir))
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	return identity.LoadOrCreate(a.dir)
}

// temporaryIdentity creates a throw-away identity (in a temporary directory that is
// removed again).
func temporaryIdentity() (*identity.Identity, error) {
	dir, err := os.MkdirTemp("", "chimeralink-identity-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	return identity.LoadOrCreate(dir)
}

// validIdentityPEM reports whether data holds what identity.LoadOrCreate accepts: a
// CERTIFICATE block and an "EC PRIVATE KEY" or "PRIVATE KEY" block that match.
func validIdentityPEM(data []byte) bool {
	var cert, key *pem.Block
	for rest := data; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			break
		}
		switch b.Type {
		case "CERTIFICATE":
			if cert == nil {
				cert = b
			}
		case "EC PRIVATE KEY", "PRIVATE KEY":
			if key == nil {
				key = b
			}
		}
	}
	if cert == nil || key == nil {
		return false
	}
	_, err := tls.X509KeyPair(pem.EncodeToMemory(cert), pem.EncodeToMemory(key))
	return err == nil
}

// readFileLimited reads a file of at most limit bytes (larger files are an error).
func readFileLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("file is too large")
	}
	return data, nil
}
