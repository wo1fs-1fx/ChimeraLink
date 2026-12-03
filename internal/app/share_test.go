package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"chimeralink/web"
)

// sha256Hex is the lowercase hex SHA-256 of s.
func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// groupedSum is a SHA-256 as people compare it: two lines of eight groups of four.
func groupedSum(sum string) [2]string {
	var lines [2]string
	for l := range 2 {
		var groups []string
		for g := range 8 {
			i := l*32 + g*4
			groups = append(groups, sum[i:i+4])
		}
		lines[l] = strings.Join(groups, " ")
	}
	return lines
}

// sharedInfo is ShareInfo as JSON, read without the Go type (the fields this file checks).
type sharedInfo struct {
	Enabled bool             `json:"enabled"`
	URLs    []string         `json:"urls"`
	Files   []map[string]any `json:"files"`
}

// shareOn turns sharing on through the local API and returns the page's base URL.
func shareOn(t *testing.T, e *testEnv) (sharedInfo, string) {
	t.Helper()
	var info sharedInfo
	e.call("POST", "/api/local/share-app", map[string]bool{"enabled": true}, 200, &info)
	if !info.Enabled || len(info.URLs) != 1 {
		t.Fatalf("share info = %+v", info)
	}
	return info, strings.TrimSuffix(info.URLs[0], "/")
}

// shareGet requests a path of the download page.
func shareGet(t *testing.T, base, path string, header map[string]string) (int, []byte, http.Header) {
	t.Helper()
	return shareDo(t, "GET", base, path, header)
}

func shareDo(t *testing.T, method, base, path string, header map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 10 * time.Second}
	defer hc.CloseIdleConnections()
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b, resp.Header
}

func sumOfFile(files []map[string]any, name string) string {
	for _, f := range files {
		if f["name"] == name {
			s, _ := f["sha256"].(string)
			return s
		}
	}
	return "(not shared)"
}

// The page offers builds over plain HTTP, so another computer can't tell a swapped file
// by its size: the sharing computer shows each build's SHA-256 (ShareInfo, the share
// dialog) and the page shows it under each download, with how to check the file.
func TestShareShowsEachBuildsSHA256(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	inst := e.a.share.sourceDir
	builds := map[string]string{
		"chimeralink-linux-x64":       "ELF linux build",
		"ChimeraLink-macOS.zip":       "PK mac build",
		"ChimeraLink-Windows-x64.exe": "MZ windows build",
	}
	for name, content := range builds {
		writeFile(t, filepath.Join(inst, name), content)
	}
	events := e.openEvents(t.Context())
	events.nextNamed(t, "hello")
	info, base := shareOn(t, e)
	for name, content := range builds {
		if got := sumOfFile(info.Files, name); got != sha256Hex(content) {
			t.Errorf("ShareInfo %s sha256 = %q, want %s", name, got, sha256Hex(content))
		}
	}
	if d := events.nextNamed(t, "share"); !strings.Contains(d, `"sha256":"`+sha256Hex("ELF linux build")+`"`) {
		t.Errorf("share event without the SHA-256: %s", d)
	}

	code, body, _ := shareGet(t, base, "/", map[string]string{"User-Agent": "Mozilla/5.0 (X11; Linux x86_64)"})
	page := html.UnescapeString(string(body))
	if code != 200 {
		t.Fatalf("page = %d", code)
	}
	commands := map[string]string{
		"chimeralink-linux-x64":       "sha256sum chimeralink-linux-x64",
		"ChimeraLink-macOS.zip":       "shasum -a 256 ChimeraLink-macOS.zip",
		"ChimeraLink-Windows-x64.exe": "certutil -hashfile ChimeraLink-Windows-x64.exe SHA256",
	}
	for name, content := range builds {
		lines := groupedSum(sha256Hex(content))
		if want := `<code class="sum-value"><span>` + lines[0] + `</span><span>` + lines[1] + `</span></code>`; !strings.Contains(page, want) {
			t.Errorf("page lacks the grouped SHA-256 of %s (%s)", name, want)
		}
		if !strings.Contains(page, "run <code>"+commands[name]+"</code> in the folder you saved it to") {
			t.Errorf("page lacks how to check %s: %q", name, commands[name])
		}
		// Under its own download: the value comes after the file's link, before the next card.
		link := strings.Index(page, `href="/download/`+name+`"`)
		value := strings.Index(page, lines[0])
		next := strings.Index(page[link+1:], `href="/download/`)
		if link < 0 || value < link || (next >= 0 && value > link+1+next) {
			t.Errorf("the SHA-256 of %s is not under its download", name)
		}
	}
	if n := strings.Count(page, "Check this value on the computer that shares it."); n != len(builds) {
		t.Errorf("the hint shows %d times, want %d", n, len(builds))
	}
	if strings.Contains(page, "<script") {
		t.Error("the page must contain no script")
	}
}

// SHA-256 values are worked out once per enable, and a build that didn't change (same
// size and modification time) isn't read again when sharing is turned on again.
func TestShareChecksumsOncePerEnableCachedBySizeAndTime(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	p := writeFile(t, filepath.Join(e.a.share.sourceDir, "chimeralink-linux-x64"), "first build")
	when := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
	stateSum := func() string {
		t.Helper()
		var st struct {
			Share sharedInfo `json:"share"`
		}
		e.call("GET", "/api/local/state", nil, 200, &st)
		return sumOfFile(st.Share.Files, "chimeralink-linux-x64")
	}
	info, _ := shareOn(t, e)
	if got := sumOfFile(info.Files, "chimeralink-linux-x64"); got != sha256Hex("first build") {
		t.Fatalf("sha256 = %q", got)
	}

	// Rewritten with the same size and time: the cached value stays (the file isn't read again).
	if err := os.WriteFile(p, []byte("other build"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
	if got := stateSum(); got != sha256Hex("first build") {
		t.Errorf("the state reads the file again: %q", got)
	}
	e.call("POST", "/api/local/share-app", map[string]bool{"enabled": false}, 200, nil)
	if info, _ = shareOn(t, e); sumOfFile(info.Files, "chimeralink-linux-x64") != sha256Hex("first build") {
		t.Errorf("an unchanged size and time read the file again: %q", sumOfFile(info.Files, "chimeralink-linux-x64"))
	}

	// A new modification time: read again (also when sharing is only extended).
	later := when.Add(time.Minute)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	if info, _ = shareOn(t, e); sumOfFile(info.Files, "chimeralink-linux-x64") != sha256Hex("other build") {
		t.Errorf("a changed build keeps its old SHA-256: %q", sumOfFile(info.Files, "chimeralink-linux-x64"))
	}
	// A new size: read again, and the size follows.
	if err := os.WriteFile(p, []byte("a third, longer build"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	info, _ = shareOn(t, e)
	if sumOfFile(info.Files, "chimeralink-linux-x64") != sha256Hex("a third, longer build") || info.Files[0]["size"] != float64(len("a third, longer build")) {
		t.Errorf("after a new size: %+v", info.Files)
	}
}

// A build that can't be read can't be vouched for: it is left out (and logged); the
// others are still shared.
func TestShareLeavesOutUnreadableBuilds(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file this user can't read")
	}
	e := newTestEnv(t, ModeHeadless)
	inst := e.a.share.sourceDir
	writeFile(t, filepath.Join(inst, "chimeralink-linux-x64"), "ELF linux build")
	locked := writeFile(t, filepath.Join(inst, "ChimeraLink-Windows-x64.exe"), "MZ windows build")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	info, base := shareOn(t, e)
	if len(info.Files) != 1 || info.Files[0]["name"] != "chimeralink-linux-x64" {
		t.Fatalf("files = %+v", info.Files)
	}
	if code, _, _ := shareGet(t, base, "/download/ChimeraLink-Windows-x64.exe", nil); code != 404 {
		t.Errorf("the unreadable build is still offered (%d)", code)
	}
	if log, _ := os.ReadFile(filepath.Join(e.dir, logFileName)); !strings.Contains(string(log), "download page: leaving out ChimeraLink-Windows-x64.exe") {
		t.Errorf("not logged:\n%s", log)
	}
}

// The page uses Archivo like the window: served by the page's own origin (the only
// fonts its CSP allows), as font/woff, never sniffed, cacheable.
func TestShareServesTheFont(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	writeFile(t, filepath.Join(e.a.share.sourceDir, "chimeralink-linux-x64"), "ELF linux build")
	_, base := shareOn(t, e)
	want, err := fs.ReadFile(web.Static(), "fonts/archivo-var.woff")
	if err != nil {
		t.Fatal(err)
	}
	code, body, h := shareGet(t, base, "/fonts/archivo-var.woff", nil)
	if code != 200 || !bytes.Equal(body, want) || h.Get("Content-Type") != "font/woff" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(h.Get("Cache-Control"), "max-age=") || strings.Contains(h.Get("Cache-Control"), "no-store") || h.Get("ETag") == "" {
		t.Fatalf("font = %d, %d bytes, %v", code, len(body), h)
	}
	if code, _, _ := shareGet(t, base, "/fonts/archivo-var.woff", map[string]string{"If-None-Match": h.Get("ETag")}); code != 304 {
		t.Errorf("a cached font is sent again (%d)", code)
	}
	if code, body, h := shareDo(t, "HEAD", base, "/fonts/archivo-var.woff", nil); code != 200 || len(body) != 0 || h.Get("Content-Length") != strconv.Itoa(len(want)) {
		t.Errorf("HEAD = %d %d %v", code, len(body), h)
	}
	for _, p := range []string{"/fonts/", "/fonts/OFL.txt", "/fonts/../index.html", "/style.css", "/fonts/archivo-var.woff2"} {
		if code, _, _ := shareGet(t, base, p, nil); code != 404 {
			t.Errorf("GET %s = %d, want 404 (only the one font is served)", p, code)
		}
	}

	_, body, h = shareGet(t, base, "/", nil)
	page := string(body)
	if csp := h.Get("Content-Security-Policy"); csp != "default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'" {
		t.Errorf("CSP = %q", csp)
	}
	if !strings.Contains(page, `@font-face { font-family: "Archivo"; src: url("/fonts/archivo-var.woff") format("woff");`) ||
		!strings.Contains(page, `font: 15px/1.55 "Archivo", system-ui`) {
		t.Error("the page's stylesheet doesn't use the font")
	}
}

// The page draws the window's still mark: the same markup as the mark in
// web/static/index.html, whose paints (the gradient #mark-lit and the glow #mark-glow) are
// in that file's sprite and whose dots are #mark (web/static/_test/lib.test.mjs checks
// both against lib.js MARK_SVG too).
func TestSharePageDrawsTheWindowsMark(t *testing.T) {
	index, err := fs.ReadFile(web.Static(), "index.html")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(string(index), `<defs><linearGradient id="mark-lit" `)
	paints, _, closed := strings.Cut(rest, "</defs>")
	if !found || !closed || !strings.Contains(paints, `<filter id="mark-glow" `) {
		t.Fatal("index.html has no paints for the mark (#mark-lit, #mark-glow)")
	}
	_, rest, found = strings.Cut(string(index), `<symbol id="mark" viewBox="0 0 18 14">`)
	dots, _, closed := strings.Cut(rest, "</symbol>")
	if !found || !closed || !strings.Contains(dots, `<g fill="url(#mark-lit)"><circle `) {
		t.Fatal("index.html has no still mark (#mark)")
	}
	mark := `<defs><linearGradient id="mark-lit" ` + paints + `</defs>` + dots
	e := newTestEnv(t, ModeHeadless)
	writeFile(t, filepath.Join(e.a.share.sourceDir, "chimeralink-linux-x64"), "ELF linux build")
	_, base := shareOn(t, e)
	code, body, _ := shareGet(t, base, "/", nil)
	page := string(body)
	if code != 200 {
		t.Fatalf("page = %d", code)
	}
	if want := `<svg class="mark" viewBox="0 0 18 14" aria-hidden="true" focusable="false">` + mark + `</svg>`; !strings.Contains(page, want) {
		t.Error("the page's mark is not the window's")
	}
	if !strings.Contains(page, ".mark { display: block; width: 72px; height: 56px;") {
		t.Error("the mark is not drawn at 72 x 56 (4 px a block)")
	}
}

// LICENSE and THIRD_PARTY_NOTICES.md next to the shared builds are linked from the
// page as plain text; nothing else of that folder is served.
func TestShareLinksTheLicenses(t *testing.T) {
	e := newTestEnv(t, ModeHeadless)
	inst := e.a.share.sourceDir
	writeFile(t, filepath.Join(inst, "chimeralink-linux-x64"), "ELF linux build")
	writeFile(t, filepath.Join(inst, "secret.txt"), "not shared")

	// None there: no links, nothing served.
	_, base := shareOn(t, e)
	_, body, _ := shareGet(t, base, "/", nil)
	if strings.Contains(string(body), "Licenses:") || strings.Contains(string(body), "/licenses/") {
		t.Error("license links without license files")
	}
	if code, _, _ := shareGet(t, base, "/licenses/LICENSE", nil); code != 404 {
		t.Errorf("GET /licenses/LICENSE without the file = %d", code)
	}

	license := "MIT License\n\nCopyright (c) 2026 Example Author\n"
	notices := "# Third-party notices\n\n<b>not markup</b>\n" + strings.Repeat("A component, its license and its copyright line.\n", 100) // whole, past 512 bytes
	writeFile(t, filepath.Join(inst, "LICENSE"), license)
	writeFile(t, filepath.Join(inst, "THIRD_PARTY_NOTICES.md"), notices)
	_, base = shareOn(t, e) // turned on again: it looks again
	_, body, _ = shareGet(t, base, "/", nil)
	if want := `<p>Licenses: <a href="/licenses/LICENSE">ChimeraLink</a> · <a href="/licenses/THIRD_PARTY_NOTICES.md">Third-party software</a></p>`; !strings.Contains(string(body), want) {
		t.Errorf("page lacks %s", want)
	}
	for name, content := range map[string]string{"LICENSE": license, "THIRD_PARTY_NOTICES.md": notices} {
		code, got, h := shareGet(t, base, "/licenses/"+name, nil)
		if code != 200 || string(got) != content || h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET /licenses/%s = %d %q %v", name, code, got, h)
		}
	}
	for _, p := range []string{"/licenses/secret.txt", "/licenses/license", "/licenses/..%2Fsecret.txt", "/licenses/", "/licenses/LICENSE/x", "/LICENSE", "/download/LICENSE"} {
		if code, _, _ := shareGet(t, base, p, nil); code != 404 {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}

	// Grown past the cap since sharing started: not served.
	if err := os.WriteFile(filepath.Join(inst, "LICENSE"), bytes.Repeat([]byte("x"), maxLicenseBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, got, _ := shareGet(t, base, "/licenses/LICENSE", nil); code != 404 || len(got) > 100 {
		t.Errorf("a LICENSE grown past the cap is served (%d, %d bytes)", code, len(got))
	}
	writeFile(t, filepath.Join(inst, "LICENSE"), license)

	// Too big, or a symbolic link: not offered.
	if err := os.WriteFile(filepath.Join(inst, "THIRD_PARTY_NOTICES.md"), bytes.Repeat([]byte("x"), maxLicenseBytes+1), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Remove(filepath.Join(inst, "LICENSE")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(inst, "secret.txt"), filepath.Join(inst, "LICENSE")); err != nil {
			t.Fatal(err)
		}
	}
	_, base = shareOn(t, e)
	_, body, _ = shareGet(t, base, "/", nil)
	if strings.Contains(string(body), "/licenses/THIRD_PARTY_NOTICES.md") {
		t.Error("an oversized notices file is linked")
	}
	if code, _, _ := shareGet(t, base, "/licenses/THIRD_PARTY_NOTICES.md", nil); code != 404 {
		t.Errorf("an oversized notices file is served (%d)", code)
	}
	if runtime.GOOS != "windows" {
		if code, got, _ := shareGet(t, base, "/licenses/LICENSE", nil); code != 404 || strings.Contains(string(got), "not shared") {
			t.Errorf("a LICENSE symlink is followed (%d %q)", code, got)
		}
	}

	// Gone once sharing is off.
	e.call("POST", "/api/local/share-app", map[string]bool{"enabled": false}, 200, nil)
	e.a.share.mu.Lock()
	left := e.a.share.licenses
	e.a.share.mu.Unlock()
	if left != nil {
		t.Error("the license paths outlive sharing")
	}
}

// On Linux and Windows the running executable is shared: license files next to it are
// "next to the shared build" too.
func TestShareLinksTheLicensesNextToTheRunningBuild(t *testing.T) {
	if selfBuildName(runtime.GOOS, runtime.GOARCH) == "" {
		t.Skip("this OS doesn't share its own executable")
	}
	e := newTestEnv(t, ModeHeadless)
	bin := t.TempDir()
	exe := writeFile(t, filepath.Join(bin, "chimeralink"), "the running build")
	writeFile(t, filepath.Join(bin, "LICENSE"), "MIT License\n")
	e.a.sys.executablePath = func() (string, error) { return exe, nil }
	e.a.share.skipSelf = false
	info, err := e.a.share.enable() // from this goroutine: the fields above are read here
	if err != nil {
		t.Fatal(err)
	}
	name := selfBuildName(runtime.GOOS, runtime.GOARCH)
	if len(info.Files) != 1 || info.Files[0].Name != name || info.Files[0].SHA256 != sha256Hex("the running build") {
		t.Fatalf("files = %+v", info.Files)
	}
	base := strings.TrimSuffix(info.URLs[0], "/")
	if code, got, _ := shareGet(t, base, "/licenses/LICENSE", nil); code != 200 || string(got) != "MIT License\n" {
		t.Errorf("GET /licenses/LICENSE = %d %q", code, got)
	}
	if code, _, _ := shareGet(t, base, "/licenses/THIRD_PARTY_NOTICES.md", nil); code != 404 {
		t.Errorf("a missing notices file = %d", code)
	}
}

func TestShareSumHelpers(t *testing.T) {
	sum := sha256Hex("x")
	if got := sumLines(sum); len(got) != 2 || got[0] != groupedSum(sum)[0] || got[1] != groupedSum(sum)[1] || len(got[0]) != 39 {
		t.Errorf("sumLines = %q", got)
	}
	for _, bad := range []string{"", "abc", sum + "0", sum[:63]} {
		if got := sumLines(bad); got != nil {
			t.Errorf("sumLines(%q) = %q", bad, got)
		}
	}
	for _, c := range shareCatalog {
		if shareSumCommand(c.kind, c.name) == "" || !strings.HasSuffix(strings.TrimSuffix(shareSumCommand(c.kind, c.name), " SHA256"), c.name) {
			t.Errorf("no check command for %s: %q", c.name, shareSumCommand(c.kind, c.name))
		}
	}
	if shareSumCommand("other", "x") != "" {
		t.Error("a command for an unknown kind")
	}
}
