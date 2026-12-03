package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"chimeralink/internal/protocol"
	"chimeralink/internal/version"
	"chimeralink/web"
)

// shareDuration is how long the download page stays up after being enabled.
const shareDuration = 30 * time.Minute

// shareCatalog lists the builds the download page may offer, by canonical file name,
// in display order (Linux first: docs/SPEC.md §8.5). Only these exact names are ever
// served.
var shareCatalog = []struct{ name, label, kind string }{
	{"chimeralink-linux-x64", "Linux (x86-64)", "linux-x64"},
	{"chimeralink-linux-arm64", "Linux (ARM64, e.g. Raspberry Pi)", "linux-arm64"},
	{"ChimeraLink-macOS.zip", "macOS", "macos"},
	{"ChimeraLink-macOS.dmg", "macOS", "macos"},
	{"ChimeraLink.dmg", "macOS", "macos"},
	{"ChimeraLink-Windows-x64.exe", "Windows (64-bit, untested)", "windows"},
}

// shareLicenses are the license files the download page links to when they sit next to
// the shared builds (the build scripts put them there), with their link texts, in
// display order. Only these exact names are ever served, and only as plain text.
var shareLicenses = []struct{ name, label string }{
	{"LICENSE", "ChimeraLink"},
	{"THIRD_PARTY_NOTICES.md", "Third-party software"},
}

// maxLicenseBytes caps the size of a license file the page serves.
const maxLicenseBytes = 1 << 20

// shareFontPath is the Archivo font of the window (web/static), which the download page
// uses too: GET /fonts/archivo-var.woff on the page's own origin.
const shareFontPath = "fonts/archivo-var.woff"

// selfBuildName is the canonical download name of a running executable built for
// goos/goarch ("" when there is none).
func selfBuildName(goos, goarch string) string {
	switch goos + "/" + goarch {
	case "windows/amd64":
		return "ChimeraLink-Windows-x64.exe"
	case "linux/amd64":
		return "chimeralink-linux-x64"
	case "linux/arm64":
		return "chimeralink-linux-arm64"
	}
	return ""
}

// shareEntry is one downloadable file.
type shareEntry struct {
	name, label, kind, path string
	size                    int64
	modTime                 time.Time
	sum                     string // SHA-256 of the file in lowercase hex, computed when sharing is enabled
}

// shareSum is a file's SHA-256, valid while the file keeps the size and modification
// time it had when it was read.
type shareSum struct {
	size    int64
	modTime time.Time
	sum     string
}

// shareServer is the opt-in "Get ChimeraLink" page: plain HTTP on all interfaces (port
// 47476, else OS-assigned), serving a fixed set of files for 30 minutes.
type shareServer struct {
	a *App

	// Overridable for tests.
	bindHost   string // "" = all IPv4 interfaces
	listenPort int
	sourceDir  string // installers directory ("" = derived from the executable)
	skipSelf   bool   // do not offer the running executable

	mu       sync.Mutex
	srv      *http.Server
	port     int
	files    map[string]shareEntry
	order    []string
	licenses map[string]string // license file name (shareLicenses) -> path
	expires  time.Time
	timer    *time.Timer
	closed   bool

	// sumMu serialises the checksums of concurrent enables and guards sums: the
	// SHA-256 of every file shared so far, by path, so sharing again doesn't read the
	// builds that didn't change.
	sumMu sync.Mutex
	sums  map[string]shareSum
}

func newShareServer(a *App) *shareServer {
	return &shareServer{a: a, listenPort: protocol.DefaultSharePort}
}

// enable starts (or extends) sharing and returns the new ShareInfo. The builds' SHA-256
// values are worked out here, once per enable, before the page offers them.
func (s *shareServer) enable() (ShareInfo, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return s.info(), newError(http.StatusServiceUnavailable, "ChimeraLink is shutting down.")
	}
	files, order, licenses := s.collect()
	order = s.checksum(files, order) // reads the builds: not while holding s.mu
	if len(order) == 0 {
		return s.info(), newError(http.StatusConflict, "This copy of ChimeraLink doesn't include installers for other computers.")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.infoLocked(), newError(http.StatusServiceUnavailable, "ChimeraLink is shutting down.")
	}
	s.files, s.order, s.licenses = files, order, licenses
	if s.srv == nil {
		if err := s.startLocked(); err != nil {
			s.files, s.order, s.licenses = nil, nil, nil
			return s.infoLocked(), newError(http.StatusInternalServerError, "Couldn't start the download page: %v", err)
		}
	}
	s.expires = time.Now().Add(shareDuration)
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(shareDuration, s.expire)
	info := s.infoLocked()
	s.a.hub.publish("share", info)
	s.a.logf("sharing ChimeraLink downloads on port %d: %s", s.port, strings.Join(order, ", "))
	return info, nil
}

// startLocked binds and serves the page. Called with s.mu held.
func (s *shareServer) startLocked() error {
	host := s.bindHost
	if host == "" {
		host = "0.0.0.0"
	}
	var ln net.Listener
	var err error
	if s.listenPort > 0 {
		ln, err = net.Listen("tcp4", net.JoinHostPort(host, strconv.Itoa(s.listenPort)))
	}
	if ln == nil {
		ln, err = net.Listen("tcp4", net.JoinHostPort(host, "0"))
	}
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           s.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          s.a.log.std("share: "),
	}
	s.srv = srv
	s.port = ln.Addr().(*net.TCPAddr).Port
	s.a.loops.Go(func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.a.logf("download page stopped: %v", err)
		}
	})
	return nil
}

// expire turns sharing off when its time is up (unless it was extended meanwhile).
func (s *shareServer) expire() {
	s.mu.Lock()
	extended := !s.expires.IsZero() && time.Now().Before(s.expires)
	s.mu.Unlock()
	if !extended {
		s.disable(true)
	}
}

// disable stops sharing; publish emits the "share" event. disable(false) is used at
// shutdown and also refuses later enables.
func (s *shareServer) disable(publish bool) ShareInfo {
	s.mu.Lock()
	if !publish {
		s.closed = true
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	srv := s.srv
	s.srv, s.files, s.order, s.licenses, s.port, s.expires = nil, nil, nil, nil, 0, time.Time{}
	info := s.infoLocked()
	if publish {
		s.a.hub.publish("share", info)
	}
	s.mu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if err := srv.Shutdown(ctx); err != nil {
			_ = srv.Close()
		}
		cancel()
		s.a.logf("stopped sharing ChimeraLink downloads")
	}
	return info
}

// info returns the current ShareInfo.
func (s *shareServer) info() ShareInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *shareServer) infoLocked() ShareInfo {
	info := ShareInfo{URLs: []string{}, Files: []ShareFile{}}
	if s.srv == nil {
		return info
	}
	info.Enabled = true
	port := strconv.Itoa(s.port)
	if s.bindHost != "" {
		info.URLs = append(info.URLs, "http://"+net.JoinHostPort(s.bindHost, port)+"/")
	} else {
		for _, ia := range s.a.localAddrs() {
			u := "http://" + net.JoinHostPort(ia.IP, port) + "/"
			if !slices.Contains(info.URLs, u) {
				info.URLs = append(info.URLs, u)
			}
		}
	}
	exp := s.expires.UTC()
	info.ExpiresAt = &exp
	for _, name := range s.order {
		e := s.files[name]
		info.Files = append(info.Files, ShareFile{Name: e.name, Label: e.label, Size: e.size, SHA256: e.sum})
	}
	return info
}

// collect finds the files to offer: the running executable under its canonical name
// (Windows/Linux) and catalogued files from the installers directory; and the license
// files (shareLicenses) that sit next to them.
func (s *shareServer) collect() (map[string]shareEntry, []string, map[string]string) {
	files := make(map[string]shareEntry)
	var dirs []string // folders that hold a shared build
	if e, ok := s.selfEntry(); ok {
		files[e.name] = e
		dirs = append(dirs, filepath.Dir(e.path))
	}
	if dir := s.installersDir(); dir != "" {
		found := false
		for _, c := range shareCatalog {
			if _, ok := files[c.name]; ok {
				continue
			}
			p := filepath.Join(dir, c.name)
			fi, err := os.Stat(p)
			if err != nil || !fi.Mode().IsRegular() {
				continue
			}
			files[c.name] = shareEntry{name: c.name, label: c.label, kind: c.kind, path: p, size: fi.Size(), modTime: fi.ModTime()}
			found = true
		}
		if found {
			dirs = append([]string{dir}, dirs...) // the installers folder first
		}
	}
	var order []string
	for _, c := range shareCatalog {
		if _, ok := files[c.name]; ok {
			order = append(order, c.name)
		}
	}
	return files, order, licensesIn(dirs)
}

// licensesIn finds the license files in dirs (the first folder that has one wins): plain
// files only (no symbolic links), at most maxLicenseBytes.
func licensesIn(dirs []string) map[string]string {
	out := make(map[string]string)
	for _, l := range shareLicenses {
		for _, d := range dirs {
			p := filepath.Join(d, l.name)
			if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() <= maxLicenseBytes {
				out[l.name] = p
				break
			}
		}
	}
	return out
}

// checksum fills in the SHA-256 of each file in order and returns the order without
// the files it couldn't read (they are left out of the page).
func (s *shareServer) checksum(files map[string]shareEntry, order []string) []string {
	s.sumMu.Lock()
	defer s.sumMu.Unlock()
	kept := make([]string, 0, len(order))
	for _, name := range order {
		e := files[name]
		c, err := s.sumOf(e)
		if err != nil {
			s.a.logf("download page: leaving out %s: %v", e.name, err)
			delete(files, name)
			continue
		}
		e.size, e.modTime, e.sum = c.size, c.modTime, c.sum
		files[name] = e
		kept = append(kept, name)
	}
	return kept
}

// sumOf returns the SHA-256 of a file: the cached one while the file has the size and
// modification time it had when it was read, else it reads the file. Called with
// s.sumMu held.
func (s *shareServer) sumOf(e shareEntry) (shareSum, error) {
	if c, ok := s.sums[e.path]; ok && c.size == e.size && c.modTime.Equal(e.modTime) {
		return c, nil
	}
	f, err := os.Open(e.path)
	if err != nil {
		return shareSum{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return shareSum{}, err
	}
	if !fi.Mode().IsRegular() {
		return shareSum{}, errors.New("not a regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return shareSum{}, err
	}
	c := shareSum{size: fi.Size(), modTime: fi.ModTime(), sum: hex.EncodeToString(h.Sum(nil))}
	if s.sums == nil {
		s.sums = make(map[string]shareSum)
	}
	s.sums[e.path] = c
	return c, nil
}

// selfEntry offers the running executable on Windows/Linux.
func (s *shareServer) selfEntry() (shareEntry, bool) {
	name := selfBuildName(runtime.GOOS, runtime.GOARCH)
	if name == "" || s.skipSelf {
		return shareEntry{}, false
	}
	exe, err := s.executable()
	if err != nil {
		return shareEntry{}, false
	}
	fi, err := os.Stat(exe)
	if err != nil || !fi.Mode().IsRegular() {
		return shareEntry{}, false
	}
	for _, c := range shareCatalog {
		if c.name == name {
			return shareEntry{name: name, label: c.label, kind: c.kind, path: exe, size: fi.Size(), modTime: fi.ModTime()}, true
		}
	}
	return shareEntry{}, false
}

func (s *shareServer) executable() (string, error) {
	if exe, err := s.a.sys.executablePath(); err == nil && exe != "" {
		return exe, nil
	}
	return os.Executable()
}

// installersDir is <bundle>/Contents/Resources/installers on macOS, otherwise
// <exe dir>/installers.
func (s *shareServer) installersDir() string {
	if s.sourceDir != "" {
		return s.sourceDir
	}
	if b := s.a.sys.appBundlePath(); b != "" {
		return filepath.Join(b, "Contents", "Resources", "installers")
	}
	exe, err := s.executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "installers")
}

// ---- HTTP ----

func (s *shareServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handlePage)
	mux.HandleFunc("GET /download/{name}", s.handleDownload)
	mux.HandleFunc("GET /licenses/{name}", s.handleLicense)
	mux.HandleFunc("GET /"+shareFontPath, handleShareFont)
	mux.HandleFunc("/", http.NotFound)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

func (s *shareServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	s.mu.Lock()
	e, ok := s.files[name]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(e.path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": e.name}))
	if r.Method == http.MethodGet {
		s.a.logf("download page: %s is downloading %s", r.RemoteAddr, e.name)
	}
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// handleLicense serves a license file found next to the builds, as plain text. It is
// read whole (it is small), so it never grows past maxLicenseBytes while it is sent.
func (s *shareServer) handleLicense(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	p, ok := s.licenses[r.PathValue("name")]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLicenseBytes+1))
	if err != nil || len(data) > maxLicenseBytes {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeContent(w, r, "", fi.ModTime(), bytes.NewReader(data))
}

// shareFontFile is the page's font, read once from the embedded UI.
type shareFontFile struct {
	data []byte
	etag string
}

var shareFont = sync.OnceValue(func() *shareFontFile {
	data, err := fs.ReadFile(web.Static(), shareFontPath)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(data)
	return &shareFontFile{data: data, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
})

// handleShareFont serves the Archivo font the page's stylesheet loads (its CSP allows
// fonts from the page's own origin only). It never changes while a build runs, so
// browsers may keep it.
func handleShareFont(w http.ResponseWriter, r *http.Request) {
	font := shareFont()
	if font == nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "font/woff")
	h.Set("Cache-Control", "public, max-age=86400")
	h.Set("ETag", font.etag)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(font.data))
}

// sharePageCSP is the download page's Content-Security-Policy: its inline style and the
// font from its own origin, nothing else (the page has no script).
const sharePageCSP = "default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// sharePageData feeds sharePage.
type sharePageData struct {
	DeviceName string
	Version    string
	Files      []sharePageFile
	Licenses   []shareLicenseLink
}

type sharePageFile struct {
	Name, Label, SizeText string
	Recommended           bool
	SHA256                []string // the SHA-256 in two lines of eight groups (sumLines)
	SumCommand            string   // prints a downloaded file's SHA-256 on the other computer
	Steps                 []shareStep
}

type shareStep struct {
	Text, Code string
}

type shareLicenseLink struct {
	Name, Label string
}

func (s *shareServer) handlePage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	entries := make([]shareEntry, 0, len(s.order))
	for _, n := range s.order {
		entries = append(entries, s.files[n])
	}
	var licenses []shareLicenseLink
	for _, l := range shareLicenses {
		if _, ok := s.licenses[l.name]; ok {
			licenses = append(licenses, shareLicenseLink{Name: l.name, Label: l.label})
		}
	}
	s.mu.Unlock()

	rec := recommendFor(r.UserAgent())
	data := sharePageData{DeviceName: s.a.store.DeviceName(), Version: version.Version, Licenses: licenses}
	for _, e := range entries {
		data.Files = append(data.Files, sharePageFile{
			Name:        e.name,
			Label:       e.label,
			SizeText:    FormatBytes(e.size),
			Recommended: rec != "" && e.kind == rec,
			SHA256:      sumLines(e.sum),
			SumCommand:  shareSumCommand(e.kind, e.name),
			Steps:       shareSteps(e.kind, e.name),
		})
	}
	slices.SortStableFunc(data.Files, func(x, y sharePageFile) int {
		switch {
		case x.Recommended == y.Recommended:
			return 0
		case x.Recommended:
			return -1
		}
		return 1
	})

	var buf bytes.Buffer
	if err := sharePage.Execute(&buf, data); err != nil {
		s.a.logf("rendering the download page: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", sharePageCSP)
	h.Set("X-Frame-Options", "DENY")
	_, _ = w.Write(buf.Bytes())
}

// sumLines writes a SHA-256 (64 hex characters) as people compare it: two lines of
// eight groups of four ("3a7b 9c2d … 3c4d"). nil for anything else.
func sumLines(sum string) []string {
	if len(sum) != 64 {
		return nil
	}
	lines := make([]string, 0, 2)
	for l := 0; l < 64; l += 32 {
		groups := make([]string, 0, 8)
		for g := l; g < l+32; g += 4 {
			groups = append(groups, sum[g:g+4])
		}
		lines = append(lines, strings.Join(groups, " "))
	}
	return lines
}

// shareSumCommand is the command that shows a downloaded build's SHA-256 on the
// computer that downloaded it, run in the folder it was saved to.
func shareSumCommand(kind, name string) string {
	switch kind {
	case "windows":
		return "certutil -hashfile " + name + " SHA256"
	case "linux-x64", "linux-arm64":
		return "sha256sum " + name
	case "macos":
		return "shasum -a 256 " + name
	}
	return ""
}

// recommendFor guesses which build suits the browser's OS ("" when none does).
func recommendFor(userAgent string) string {
	ua := strings.ToLower(userAgent)
	switch {
	case strings.Contains(ua, "windows"):
		return "windows"
	case strings.Contains(ua, "android"), strings.Contains(ua, "iphone"), strings.Contains(ua, "ipad"):
		return ""
	case strings.Contains(ua, "macintosh"), strings.Contains(ua, "mac os x"):
		return "macos"
	case strings.Contains(ua, "linux"), strings.Contains(ua, "x11"), strings.Contains(ua, "cros"):
		if strings.Contains(ua, "aarch64") || strings.Contains(ua, "arm64") || strings.Contains(ua, "armv8") {
			return "linux-arm64"
		}
		return "linux-x64"
	}
	return ""
}

// shareSteps are the install instructions shown under each download.
func shareSteps(kind, name string) []shareStep {
	switch kind {
	case "windows":
		return []shareStep{
			{Text: "Download the file and open it."},
			{Text: "If SmartScreen says “Windows protected your PC”, click More info, then Run anyway."},
			{Text: "When Windows Firewall asks, allow ChimeraLink on Private networks."},
		}
	case "linux-x64", "linux-arm64":
		return []shareStep{
			{Text: "Download the file, open a terminal in the folder you saved it to and run:", Code: "chmod +x " + name + " && ./" + name + " install"},
		}
	case "macos":
		return []shareStep{
			{Text: "Download and open the file, then drag ChimeraLink into Applications."},
			{Text: "If macOS says it can't check the app, open System Settings → Privacy & Security and choose Open Anyway."},
			{Text: "When macOS asks, allow ChimeraLink to find devices on your local network."},
		}
	}
	return nil
}

// sharePage is the page another computer sees: the Chimera look of the window (dark,
// Archivo from this server, the mark drawn inline: the same markup as the window's mark
// in web/static/index.html, its paints and #mark), no script.
var sharePage = template.Must(template.New("share").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="dark">
<title>Get ChimeraLink</title>
<style>
@font-face { font-family: "Archivo"; src: url("/fonts/archivo-var.woff") format("woff"); font-weight: 100 900; font-stretch: 62% 125%; font-display: swap; }
:root { color-scheme: dark; --bg: #1b1e21; --panel: #22262a; --well: #15181a; --edge: #30353a; --edge-soft: #292d32; --text: #dadde0; --muted: #8f969d; --lead: #636a71; --ice: #93d4ee; --mono: ui-monospace, "SF Mono", "Cascadia Mono", Consolas, Menlo, monospace; }
* { box-sizing: border-box; }
html { background: var(--bg); -webkit-text-size-adjust: 100%; text-size-adjust: 100%; }
body { margin: 0; background: var(--bg); color: var(--text); font: 15px/1.55 "Archivo", system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Ubuntu, Cantarell, "Noto Sans", sans-serif; font-variant-numeric: tabular-nums; -webkit-font-smoothing: antialiased; }
main { max-width: 640px; margin: 0 auto; padding: 40px 16px 48px; }
.mark { display: block; width: 72px; height: 56px; margin: 0 0 18px; overflow: visible; }
h1 { font-size: 28px; font-weight: 560; font-stretch: 125%; line-height: 1.1; margin: 0 0 8px; text-wrap: balance; }
.lead { color: var(--muted); margin: 0 0 26px; text-wrap: pretty; }
.card { background-color: var(--panel); background-image: linear-gradient(180deg, #25292e, #1f2226); border: 1px solid var(--edge); border-radius: 18px; padding: 18px 20px; margin: 0 0 14px; box-shadow: inset 0 1px 0 rgba(255, 255, 255, .05), 0 10px 30px rgba(0, 0, 0, .25); }
.card.rec { border-color: rgba(147, 212, 238, .55); box-shadow: inset 0 1px 0 rgba(255, 255, 255, .05), 0 0 0 1px rgba(147, 212, 238, .16), 0 10px 30px rgba(0, 0, 0, .25); }
.badge { display: inline-block; background: rgba(147, 212, 238, .16); color: var(--ice); font-size: 12px; font-weight: 600; border-radius: 999px; padding: 2px 10px; margin: 0 0 12px; }
.row { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 12px 16px; }
.label { font-size: 17px; font-weight: 600; font-stretch: 108%; }
.meta { color: var(--muted); font-size: 13px; overflow-wrap: anywhere; }
.btn { display: inline-block; background: #2a2f34; color: var(--text); border: 1px solid #383e45; text-decoration: none; font-weight: 560; border-radius: 9px; padding: 9px 20px; box-shadow: inset 0 1px 0 rgba(255, 255, 255, .05); }
.btn:hover { background: #31373d; }
.btn.primary { background: linear-gradient(180deg, #eef0f2, #bcc1c6); color: #171a1d; border-color: #c9ced3; box-shadow: inset 0 1px 0 rgba(255, 255, 255, .7), 0 1px 2px rgba(0, 0, 0, .5); }
.btn.primary:hover { background: linear-gradient(180deg, #f6f7f8, #c9cdd2); }
.btn:focus-visible, a:focus-visible { outline: 2px solid var(--ice); outline-offset: 3px; }
.sum { margin: 14px 0 0; padding: 10px 14px; border-radius: 12px; background: var(--well); border: 1px solid var(--edge-soft); }
.sum-head { color: var(--muted); font-size: 12px; font-weight: 600; font-stretch: 112%; }
.sum-value { display: block; margin: 2px 0 0; padding: 0; background: none; border: 0; font: 13.5px/1.5 var(--mono); color: var(--text); letter-spacing: .02em; }
.sum-value span { display: block; overflow-wrap: anywhere; }
.sum-hint { margin: 6px 0 0; color: var(--muted); font-size: 12.5px; text-wrap: pretty; }
.sum-hint code { margin: 0; padding: 1px 6px; font-size: 12px; }
ol { margin: 14px 0 0; padding: 10px 14px 10px 34px; border-radius: 12px; background: var(--well); border: 1px solid var(--edge-soft); color: var(--muted); font-size: 14px; }
li { margin: 4px 0; }
code { display: inline-block; margin-top: 6px; font: 13px/1.4 var(--mono); color: var(--text); background: #0f1113; border: 1px solid var(--edge-soft); border-radius: 6px; padding: 4px 8px; overflow-wrap: anywhere; }
footer { color: var(--muted); font-size: 13px; margin-top: 26px; text-wrap: pretty; }
footer p { margin: 0; }
footer p + p { margin-top: 6px; }
footer a { color: var(--ice); text-underline-offset: 3px; }
</style>
</head>
<body>
<main>
<svg class="mark" viewBox="0 0 18 14" aria-hidden="true" focusable="false"><defs><linearGradient id="mark-lit" gradientUnits="userSpaceOnUse" x1="2.823" y1="3.481" x2="13.149" y2="16.217"><stop offset="0" stop-color="#e6e8eb"/><stop offset=".25" stop-color="#d4d6d9"/><stop offset=".5" stop-color="#bfc2c5"/><stop offset=".75" stop-color="#a7abaf"/><stop offset="1" stop-color="#898e93"/></linearGradient><filter id="mark-glow" filterUnits="userSpaceOnUse" x="6" y="6" width="6" height="6"><feGaussianBlur stdDeviation=".45"/><feComponentTransfer><feFuncA type="linear" slope=".9"/></feComponentTransfer><feMerge><feMergeNode/><feMergeNode in="SourceGraphic"/></feMerge></filter></defs><g fill="url(#mark-lit)"><circle cx="6.5" cy="0.5" r=".39"/><circle cx="7.5" cy="0.5" r=".39"/><circle cx="8.5" cy="0.5" r=".39"/><circle cx="9.5" cy="0.5" r=".39"/><circle cx="10.5" cy="0.5" r=".39"/><circle cx="11.5" cy="0.5" r=".39"/><circle cx="5.5" cy="1.5" r=".39"/><circle cx="6.5" cy="1.5" r=".39"/><circle cx="7.5" cy="1.5" r=".39"/><circle cx="8.5" cy="1.5" r=".39"/><circle cx="9.5" cy="1.5" r=".39"/><circle cx="10.5" cy="1.5" r=".39"/><circle cx="11.5" cy="1.5" r=".39"/><circle cx="12.5" cy="1.5" r=".39"/><circle cx="5.5" cy="2.5" r=".39"/><circle cx="6.5" cy="2.5" r=".39"/><circle cx="7.5" cy="2.5" r=".39"/><circle cx="8.5" cy="2.5" r=".39"/><circle cx="9.5" cy="2.5" r=".39"/><circle cx="10.5" cy="2.5" r=".39"/><circle cx="11.5" cy="2.5" r=".39"/><circle cx="12.5" cy="2.5" r=".39"/><circle cx="6.5" cy="3.5" r=".39"/><circle cx="7.5" cy="3.5" r=".39"/><circle cx="8.5" cy="3.5" r=".39"/><circle cx="9.5" cy="3.5" r=".39"/><circle cx="10.5" cy="3.5" r=".39"/><circle cx="11.5" cy="3.5" r=".39"/><circle cx="6.5" cy="4.5" r=".39"/><circle cx="7.5" cy="4.5" r=".39"/><circle cx="8.5" cy="4.5" r=".39"/><circle cx="9.5" cy="4.5" r=".39"/><circle cx="10.5" cy="4.5" r=".39"/><circle cx="11.5" cy="4.5" r=".39"/><circle cx="7.5" cy="5.5" r=".39"/><circle cx="8.5" cy="5.5" r=".39"/><circle cx="9.5" cy="5.5" r=".39"/><circle cx="10.5" cy="5.5" r=".39"/><circle cx="1.5" cy="6.5" r=".39"/><circle cx="2.5" cy="6.5" r=".39"/><circle cx="8.5" cy="6.5" r=".39"/><circle cx="9.5" cy="6.5" r=".39"/><circle cx="15.5" cy="6.5" r=".39"/><circle cx="16.5" cy="6.5" r=".39"/><circle cx="0.5" cy="7.5" r=".39"/><circle cx="1.5" cy="7.5" r=".39"/><circle cx="2.5" cy="7.5" r=".39"/><circle cx="3.5" cy="7.5" r=".39"/><circle cx="4.5" cy="7.5" r=".39"/><circle cx="13.5" cy="7.5" r=".39"/><circle cx="14.5" cy="7.5" r=".39"/><circle cx="15.5" cy="7.5" r=".39"/><circle cx="16.5" cy="7.5" r=".39"/><circle cx="17.5" cy="7.5" r=".39"/><circle cx="0.5" cy="8.5" r=".39"/><circle cx="1.5" cy="8.5" r=".39"/><circle cx="2.5" cy="8.5" r=".39"/><circle cx="3.5" cy="8.5" r=".39"/><circle cx="4.5" cy="8.5" r=".39"/><circle cx="5.5" cy="8.5" r=".39"/><circle cx="12.5" cy="8.5" r=".39"/><circle cx="13.5" cy="8.5" r=".39"/><circle cx="14.5" cy="8.5" r=".39"/><circle cx="15.5" cy="8.5" r=".39"/><circle cx="16.5" cy="8.5" r=".39"/><circle cx="17.5" cy="8.5" r=".39"/><circle cx="0.5" cy="9.5" r=".39"/><circle cx="1.5" cy="9.5" r=".39"/><circle cx="2.5" cy="9.5" r=".39"/><circle cx="3.5" cy="9.5" r=".39"/><circle cx="4.5" cy="9.5" r=".39"/><circle cx="5.5" cy="9.5" r=".39"/><circle cx="6.5" cy="9.5" r=".39"/><circle cx="11.5" cy="9.5" r=".39"/><circle cx="12.5" cy="9.5" r=".39"/><circle cx="13.5" cy="9.5" r=".39"/><circle cx="14.5" cy="9.5" r=".39"/><circle cx="15.5" cy="9.5" r=".39"/><circle cx="16.5" cy="9.5" r=".39"/><circle cx="17.5" cy="9.5" r=".39"/><circle cx="0.5" cy="10.5" r=".39"/><circle cx="1.5" cy="10.5" r=".39"/><circle cx="2.5" cy="10.5" r=".39"/><circle cx="3.5" cy="10.5" r=".39"/><circle cx="4.5" cy="10.5" r=".39"/><circle cx="5.5" cy="10.5" r=".39"/><circle cx="6.5" cy="10.5" r=".39"/><circle cx="11.5" cy="10.5" r=".39"/><circle cx="12.5" cy="10.5" r=".39"/><circle cx="13.5" cy="10.5" r=".39"/><circle cx="14.5" cy="10.5" r=".39"/><circle cx="15.5" cy="10.5" r=".39"/><circle cx="16.5" cy="10.5" r=".39"/><circle cx="17.5" cy="10.5" r=".39"/><circle cx="0.5" cy="11.5" r=".39"/><circle cx="1.5" cy="11.5" r=".39"/><circle cx="2.5" cy="11.5" r=".39"/><circle cx="3.5" cy="11.5" r=".39"/><circle cx="4.5" cy="11.5" r=".39"/><circle cx="5.5" cy="11.5" r=".39"/><circle cx="12.5" cy="11.5" r=".39"/><circle cx="13.5" cy="11.5" r=".39"/><circle cx="14.5" cy="11.5" r=".39"/><circle cx="15.5" cy="11.5" r=".39"/><circle cx="16.5" cy="11.5" r=".39"/><circle cx="17.5" cy="11.5" r=".39"/><circle cx="0.5" cy="12.5" r=".39"/><circle cx="1.5" cy="12.5" r=".39"/><circle cx="2.5" cy="12.5" r=".39"/><circle cx="3.5" cy="12.5" r=".39"/><circle cx="4.5" cy="12.5" r=".39"/><circle cx="13.5" cy="12.5" r=".39"/><circle cx="14.5" cy="12.5" r=".39"/><circle cx="15.5" cy="12.5" r=".39"/><circle cx="16.5" cy="12.5" r=".39"/><circle cx="17.5" cy="12.5" r=".39"/><circle cx="1.5" cy="13.5" r=".39"/><circle cx="2.5" cy="13.5" r=".39"/><circle cx="15.5" cy="13.5" r=".39"/><circle cx="16.5" cy="13.5" r=".39"/></g><g fill="#8ecde6"><circle cx="8.5" cy="8.5" r=".39" filter="url(#mark-glow)"/><circle cx="9.5" cy="8.5" r=".39" filter="url(#mark-glow)"/><circle cx="8.5" cy="9.5" r=".39" filter="url(#mark-glow)"/><circle cx="9.5" cy="9.5" r=".39" filter="url(#mark-glow)"/></g></svg>
<h1>Get ChimeraLink</h1>
<p class="lead">Download ChimeraLink from {{.DeviceName}} to send files, folders and text between computers on this network.</p>
{{range .Files}}
<section class="card{{if .Recommended}} rec{{end}}">
{{if .Recommended}}<span class="badge">Recommended for this computer</span>{{end}}
<div class="row">
<div><div class="label">{{.Label}}</div><div class="meta">{{.Name}} · {{.SizeText}}</div></div>
<a class="btn{{if .Recommended}} primary{{end}}" href="/download/{{.Name}}" download="{{.Name}}">Download</a>
</div>
{{if .SHA256}}<div class="sum">
<div class="sum-head">SHA-256</div>
<code class="sum-value">{{range .SHA256}}<span>{{.}}</span>{{end}}</code>
<p class="sum-hint">Check this value on the computer that shares it.{{if .SumCommand}} To see the value of the file you downloaded, run <code>{{.SumCommand}}</code> in the folder you saved it to.{{end}}</p>
</div>{{end}}
{{if .Steps}}<ol>{{range .Steps}}<li>{{.Text}}{{if .Code}}<br><code>{{.Code}}</code>{{end}}</li>{{end}}</ol>{{end}}
</section>
{{else}}
<section class="card">No downloads are available right now.</section>
{{end}}
<footer>
<p>ChimeraLink {{.Version}} · This page is available only while sharing is turned on in ChimeraLink on {{.DeviceName}}.</p>
{{if .Licenses}}<p>Licenses: {{range $i, $l := .Licenses}}{{if $i}} · {{end}}<a href="/licenses/{{$l.Name}}">{{$l.Label}}</a>{{end}}</p>{{end}}
</footer>
</main>
</body>
</html>
`))
