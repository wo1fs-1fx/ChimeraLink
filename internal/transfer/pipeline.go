package transfer

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"chimeralink/internal/fsutil"
	"chimeralink/internal/protocol"
)

const (
	partialDirName  = ".chimeralink-partial"
	copyBufferSize  = 256 << 10
	stalePartialAge = 24 * time.Hour
)

// receiveError classifies receive failures: local ones (writing or placing files on
// this device) versus a broken incoming stream.
type receiveError struct {
	local bool
	err   error
}

func (e *receiveError) Error() string { return e.err.Error() }
func (e *receiveError) Unwrap() error { return e.err }

func diskErr(err error) error   { return &receiveError{local: true, err: err} }
func streamErr(err error) error { return &receiveError{err: err} }

// HandleUpload implements peer.Handler.
//
// Status codes: 200 done; 400 size mismatch or broken stream; 403 wrong token; 404
// unknown transfer (or not offered by senderID); 409 wrong state or a second upload;
// 500 the files could not be saved; 503 shutting down.
func (m *Manager) HandleUpload(ctx context.Context, senderID, transferID, token string, body io.Reader, size int64) (int, protocol.UploadResponse) {
	selfName := m.selfName()
	downloadDir := ""
	if m.opts.Policy != nil {
		downloadDir = m.opts.Policy.DownloadDir()
	}
	x, upCtx, code, resp := m.beginUpload(ctx, senderID, transferID, token, body, size, selfName)
	if x == nil {
		return code, resp
	}
	defer m.wg.Done()
	defer m.dropManifest(x) // the receive pipeline below is its last reader
	stopTicker := m.startTicker(x)
	defer stopTicker()

	saved, files, err := m.receive(upCtx, x, downloadDir, body)
	if err != nil {
		return m.failUpload(x, err, selfName)
	}
	m.mu.Lock()
	x.savedPaths = saved
	ok := m.transitionLocked(x, StateDone, "")
	m.mu.Unlock()
	if ok {
		m.afterTerminal()
	}
	m.logf("transfer: %s: received %d files from %s", x.id, files, x.peer.Name)
	return http.StatusOK, protocol.UploadResponse{Status: protocol.StatusDone, Received: files}
}

// beginUpload validates an upload request and marks the transfer as uploading. On
// success it returns the transfer and a context that ends when the transfer does;
// the caller must call m.wg.Done when finished.
func (m *Manager) beginUpload(ctx context.Context, senderID, transferID, token string, body io.Reader, size int64, selfName string) (*xfer, context.Context, int, protocol.UploadResponse) {
	m.mu.Lock()
	x, ok := m.transfers[transferID]
	switch {
	case !ok || x.dir != Incoming || x.peer.ID != senderID:
		m.mu.Unlock()
		return nil, nil, http.StatusNotFound, uploadError("unknown transfer")
	case m.closed:
		m.mu.Unlock()
		return nil, nil, http.StatusServiceUnavailable, uploadError("shutting down")
	case x.kind != protocol.KindFiles || x.token == "":
		m.mu.Unlock()
		return nil, nil, http.StatusConflict, uploadError("this transfer does not take data")
	case subtle.ConstantTimeCompare([]byte(token), []byte(x.token)) != 1:
		m.mu.Unlock()
		return nil, nil, http.StatusForbidden, uploadError("invalid upload token")
	case x.state != StateTransferring:
		resp := protocol.UploadResponse{Status: x.wireStatusLocked(), Reason: x.peerReasonLocked(selfName)}
		m.mu.Unlock()
		return nil, nil, http.StatusConflict, resp
	case x.uploading:
		m.mu.Unlock()
		return nil, nil, http.StatusConflict, uploadError("the upload already started")
	case size != x.totalBytes:
		x.setPeerOutcome(protocol.StatusFailed, "The upload size does not match the offer")
		m.transitionLocked(x, StateFailed, reasonInterrupted)
		m.mu.Unlock()
		m.afterTerminal()
		return nil, nil, http.StatusBadRequest, protocol.UploadResponse{Status: protocol.StatusFailed, Reason: "The upload size does not match the offer"}
	}
	x.uploading = true
	if x.startTimer != nil {
		x.startTimer.Stop()
	}
	upCtx, cancel := context.WithCancel(ctx)
	x.cancel = cancel
	// Only a body that carries bytes is ever aborted. An empty one is complete
	// before it is read, and net/http's background read on the connection is
	// already running: moving the read deadline then would fail that read and
	// break every later request on the keep-alive connection.
	if a, ok := body.(interface{ Abort() }); ok && size > 0 {
		x.abort = a.Abort
	}
	m.wg.Add(1)
	m.mu.Unlock()
	return x, upCtx, 0, protocol.UploadResponse{}
}

func uploadError(reason string) protocol.UploadResponse {
	return protocol.UploadResponse{Status: protocol.StatusError, Reason: reason}
}

// failUpload records a failed upload and builds the response.
func (m *Manager) failUpload(x *xfer, err error, selfName string) (int, protocol.UploadResponse) {
	local, peerReason, code := describeReceiveError(err, selfName)
	if re, ok := errors.AsType[*receiveError](err); !ok || !re.local {
		m.awaitSenderCancel(x)
	}
	m.mu.Lock()
	if x.state.Terminal() {
		// Cancelled by either side (or Close) while receiving.
		resp := protocol.UploadResponse{Status: x.wireStatusLocked(), Reason: x.peerReasonLocked(selfName)}
		m.mu.Unlock()
		m.logf("transfer: %s: upload stopped: %v", x.id, err)
		return http.StatusConflict, resp
	}
	x.setPeerOutcome(protocol.StatusFailed, peerReason)
	m.transitionLocked(x, StateFailed, local)
	m.mu.Unlock()
	m.afterTerminal()
	m.logf("transfer: %s: receiving failed: %v", x.id, err)
	return code, protocol.UploadResponse{Status: protocol.StatusFailed, Reason: peerReason}
}

// awaitSenderCancel runs when the incoming stream broke: a sender that cancelled may
// have closed the stream just before its DELETE arrives, and the transfer should
// then end as "Cancelled by <sender>" rather than as a failure. It waits at most
// cancelGrace and returns at once when x already ended (cancelled by either side,
// or Close).
func (m *Manager) awaitSenderCancel(x *xfer) {
	t := time.NewTimer(m.cancelGrace)
	defer t.Stop()
	select {
	case <-x.doneCh:
	case <-t.C:
	case <-m.baseCtx.Done():
	}
}

// describeReceiveError returns the local reason, the reason for the sender and the
// HTTP status code for a receive failure.
func describeReceiveError(err error, selfName string) (local, remote string, code int) {
	re, ok := errors.AsType[*receiveError](err)
	if !ok || !re.local {
		return reasonInterrupted, reasonInterrupted, http.StatusBadRequest
	}
	switch {
	case isDiskFull(err):
		return "Not enough disk space", reasonNoSpace(selfName), http.StatusInsufficientStorage
	case errors.Is(err, fs.ErrPermission):
		return "Can't write to the download folder", selfName + " can't save files to its download folder", http.StatusInternalServerError
	default:
		return "Couldn't save the files", selfName + " couldn't save the files", http.StatusInternalServerError
	}
}

// receive streams the upload into a private temporary tree and then moves every
// top-level item into downloadDir. On failure everything it created is removed.
func (m *Manager) receive(ctx context.Context, x *xfer, downloadDir string, body io.Reader) (saved []string, files int, err error) {
	if downloadDir == "" || !filepath.IsAbs(downloadDir) {
		return nil, 0, diskErr(errors.New("no download folder is configured"))
	}
	xferDir, err := m.makePartialDir(downloadDir, x.id)
	if err != nil {
		return nil, 0, diskErr(err)
	}
	placed := false
	defer func() {
		if !placed {
			m.removePartial(downloadDir, xferDir)
		}
	}()

	tr := fsutil.NewTreeResolver(xferDir)
	// Everything received is marked as coming from another computer (macOS
	// quarantine) as it is created in the temporary folder, so nothing becomes
	// visible in the download folder without the mark.
	mark := m.newMarker(x, xferDir)
	buf := make([]byte, copyBufferSize)
	type dirTime struct {
		path  string
		mtime int64
	}
	var dirs []dirTime
	dirMTimes := make(map[string]int64) // temp path → manifest mtime, for placement
	for _, e := range x.files {
		if err := ctx.Err(); err != nil {
			return nil, 0, streamErr(err)
		}
		p, err := tr.Resolve(e.Path, e.Dir) // creates the entry's folders
		if err != nil {
			return nil, 0, diskErr(err)
		}
		if e.Dir {
			mark.folders(p)
			dirs = append(dirs, dirTime{p, e.ModTime})
			dirMTimes[p] = e.ModTime
			continue
		}
		mark.folders(filepath.Dir(p))
		if err := m.writeFile(ctx, x, p, e, body, buf, mark); err != nil {
			return nil, 0, err
		}
		files++
	}
	// Writing into folders updates their mtimes, so set them last, deepest first.
	for i := len(dirs) - 1; i >= 0; i-- {
		setModTime(dirs[i].path, dirs[i].mtime)
	}
	saved, err = m.place(x, downloadDir, xferDir, tr.TopLevel(), dirMTimes, mark.item)
	if err != nil {
		return nil, 0, err
	}
	placed = true
	m.removePartial(downloadDir, xferDir)
	return saved, files, nil
}

// writeFile creates path exclusively (never through an existing file or symlink),
// marks it (before any content is written) and copies exactly e.Size bytes from body
// into it. It is executable only when the manifest says so and the transfer was
// accepted from a trusted sender (x.keepExec, set before the upload could start).
func (m *Manager) writeFile(ctx context.Context, x *xfer, path string, e protocol.FileEntry, body io.Reader, buf []byte, mark *marker) error {
	mode := fileMode(e.Exec && x.keepExec)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return diskErr(err)
	}
	mark.file(f)
	if err := m.copyExactly(ctx, x, f, body, e.Size, buf); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return diskErr(err)
	}
	if runtime.GOOS != "windows" {
		// Apply the documented mode regardless of the umask.
		_ = os.Chmod(path, mode)
	}
	setModTime(path, e.ModTime)
	return nil
}

// copyExactly copies n bytes from src to dst in buffer-sized chunks, counting
// progress. A short stream is an error.
func (m *Manager) copyExactly(ctx context.Context, x *xfer, dst io.Writer, src io.Reader, n int64, buf []byte) error {
	for n > 0 {
		if err := ctx.Err(); err != nil {
			return streamErr(err)
		}
		chunk := buf[:min(n, int64(len(buf)))]
		got, rerr := io.ReadFull(src, chunk)
		if got > 0 {
			if _, werr := dst.Write(chunk[:got]); werr != nil {
				return diskErr(werr)
			}
			n -= int64(got)
			x.doneBytes.Add(int64(got))
			if m.recvChunkHook != nil {
				m.recvChunkHook()
			}
		}
		if rerr != nil {
			return streamErr(rerr)
		}
	}
	return nil
}

func fileMode(exec bool) os.FileMode {
	if exec {
		return 0o755
	}
	return 0o644
}

// setModTime applies a manifest mtime (unix ms; ≤ 0 means unknown). Best effort.
func setModTime(path string, ms int64) {
	if ms <= 0 {
		return
	}
	t := time.UnixMilli(ms)
	if t.Year() > 9999 {
		return
	}
	_ = os.Chtimes(path, time.Time{}, t)
}

// place moves every top-level item of a completed transfer from xferDir into
// downloadDir under a free name. Once it starts the transfer can no longer be
// cancelled. On failure, items already moved are taken back (all-or-nothing).
// dirMTimes (temp path → manifest mtime) restores folder mtimes that a move to a new
// parent may have changed; mark is applied to what a cross-device copy creates.
func (m *Manager) place(x *xfer, downloadDir, xferDir string, top []string, dirMTimes map[string]int64, mark func(string)) ([]string, error) {
	m.placeMu.Lock()
	defer m.placeMu.Unlock()
	m.mu.Lock()
	if x.state != StateTransferring {
		m.mu.Unlock()
		return nil, streamErr(context.Canceled)
	}
	x.placing = true
	m.mu.Unlock()

	type move struct{ src, dst string }
	var moved []move
	undo := func() {
		for i := len(moved) - 1; i >= 0; i-- {
			if err := os.Rename(moved[i].dst, moved[i].src); err != nil {
				_ = os.RemoveAll(moved[i].dst)
			}
		}
	}
	saved := make([]string, 0, len(top))
	for _, name := range top {
		src := filepath.Join(xferDir, name)
		fi, err := os.Lstat(src)
		if err != nil {
			undo()
			return nil, diskErr(err)
		}
		dst, err := moveUnique(src, downloadDir, name, fi.IsDir(), mark)
		if err != nil {
			undo()
			return nil, diskErr(err)
		}
		moved = append(moved, move{src, dst})
		saved = append(saved, dst)
		if mt, ok := dirMTimes[src]; ok {
			setModTime(dst, mt)
		}
	}
	return saved, nil
}

// moveUnique moves src into dir under name or the first free "name (n)" variant,
// never replacing anything (even if another program creates the name meanwhile).
// When it has to copy (another filesystem), mark is applied to every item it
// creates, before the item's content is written.
func moveUnique(src, dir, name string, isDir bool, mark func(string)) (string, error) {
	for range 100 {
		final, err := fsutil.UniqueName(dir, name, isDir, nil)
		if err != nil {
			return "", err
		}
		dst := filepath.Join(dir, final)
		err = renameNoReplace(src, dst)
		switch {
		case err == nil:
			return dst, nil
		case errors.Is(err, fs.ErrExist):
			continue // lost a race for this name; pick the next one
		case isCrossDevice(err):
			if err := copyTree(src, dst, mark); err != nil {
				return "", err
			}
			_ = os.RemoveAll(src)
			return dst, nil
		default:
			return "", err
		}
	}
	return "", errors.New("could not find a free name in the download folder")
}

// copyTree copies a regular file or a directory tree from src to a new dst (created
// exclusively), calling mark (if not nil) on every file and folder it creates. On
// failure it removes what it created.
func copyTree(src, dst string, mark func(string)) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case fi.IsDir():
		if err := os.Mkdir(dst, 0o755); err != nil {
			return err
		}
		if mark != nil {
			mark(dst)
		}
		entries, err := os.ReadDir(src)
		if err == nil {
			for _, e := range entries {
				if err = copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), mark); err != nil {
					break
				}
			}
		}
		if err != nil {
			_ = os.RemoveAll(dst)
			return err
		}
		_ = os.Chtimes(dst, time.Time{}, fi.ModTime())
		return nil
	case fi.Mode().IsRegular():
		return copyFile(src, dst, fi, mark)
	default:
		return nil // the receive pipeline never creates anything else
	}
}

func copyFile(src, dst string, fi fs.FileInfo, mark func(string)) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if mark != nil {
		mark(dst)
	}
	_, err = io.CopyBuffer(out, in, make([]byte, copyBufferSize))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return err
	}
	_ = os.Chtimes(dst, time.Time{}, fi.ModTime())
	return nil
}

// makePartialDir creates <downloadDir>/.chimeralink-partial/<id> (fresh, private).
func (m *Manager) makePartialDir(downloadDir, id string) (string, error) {
	m.partialMu.Lock()
	defer m.partialMu.Unlock()
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		return "", err
	}
	root := filepath.Join(downloadDir, partialDirName)
	if err := ensurePlainDir(root); err != nil {
		return "", err
	}
	hideFile(root)
	dir := filepath.Join(root, id)
	err := os.Mkdir(dir, 0o700)
	if errors.Is(err, fs.ErrExist) {
		// A leftover of an earlier crash; transfer IDs are random, so start over.
		if err = os.RemoveAll(dir); err == nil {
			err = os.Mkdir(dir, 0o700)
		}
	}
	if err != nil {
		return "", err
	}
	return dir, nil
}

// ensurePlainDir makes sure p is a real directory (not a symlink or a file).
func ensurePlainDir(p string) error {
	fi, err := os.Lstat(p)
	switch {
	case err == nil && fi.IsDir():
		return nil
	case err == nil:
		// Something else squats on our reserved name (e.g. a symlink): replace it.
		if err := os.Remove(p); err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := os.Mkdir(p, 0o700); err != nil {
		if fi, lerr := os.Lstat(p); lerr == nil && fi.IsDir() {
			return nil
		}
		return err
	}
	return nil
}

// removePartial deletes a transfer's temporary folder and the partial root if it is
// now empty.
func (m *Manager) removePartial(downloadDir, xferDir string) {
	if err := os.RemoveAll(xferDir); err != nil {
		m.logf("transfer: removing %s: %v", xferDir, err)
	}
	m.partialMu.Lock()
	_ = os.Remove(filepath.Join(downloadDir, partialDirName)) // fails while not empty
	m.partialMu.Unlock()
}

// cleanStalePartials removes temporary folders that crashed transfers left behind
// (older than a day) in the current download folder, in the background.
func (m *Manager) cleanStalePartials() {
	if m.opts.Policy == nil {
		return
	}
	dir := m.opts.Policy.DownloadDir()
	if dir == "" || !filepath.IsAbs(dir) {
		return
	}
	root := filepath.Join(dir, partialDirName)
	if fi, err := os.Lstat(root); err != nil || !fi.IsDir() {
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		entries, err := os.ReadDir(root)
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() || !protocol.ValidID(e.Name()) {
				continue
			}
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > stalePartialAge {
				_ = os.RemoveAll(filepath.Join(root, e.Name()))
			}
		}
		m.partialMu.Lock()
		_ = os.Remove(root)
		m.partialMu.Unlock()
	}()
}
