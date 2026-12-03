package fsutil

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"chimeralink/internal/protocol"
)

func TestSanitizeComponent(t *testing.T) {
	tests := []struct{ in, want string }{
		{"hello.txt", "hello.txt"},
		{".bashrc", ".bashrc"},
		{"con.txt", "_con.txt"},
		{"COM1", "_COM1"},
		{"lpt9.log", "_lpt9.log"},
		{"CON", "_CON"},
		{"nul", "_nul"},
		{"Aux.tar.gz", "_Aux.tar.gz"},
		{"prn .txt", "_prn .txt"},
		{"com0", "_com0"},
		{"LPT\u00b9", "_LPT\u00b9"},
		{"com\u00b2.txt", "_com\u00b2.txt"},
		{"CONIN$", "_CONIN$"},
		{"conference.txt", "conference.txt"},
		{"COM10", "COM10"},
		{"console", "console"},
		{"", "_"},
		{".", "_"},
		{"..", "_"},
		{"...", "_"},
		{" . ", "_"},
		{"../etc/passwd", ".._etc_passwd"},
		{`..\windows\system32`, ".._windows_system32"},
		{"a/b", "a_b"},
		{`a\b`, "a_b"},
		{"C:evil", "C_evil"},
		{`a*?"<>|b`, "a______b"},
		{"name. . .", "name"},
		{"file.txt.", "file.txt"},
		{"trailing   ", "trailing"},
		{"  leading", "leading"},
		{"\ttabbed\t", "_tabbed_"},
		{"a\x00b\x1fc\x7fd", "a_b_c_d"},
		{"line\nbreak", "line_break"},
		{"Cafe\u0301.txt", "Caf\u00e9.txt"}, // NFD → NFC
		{"e\u0301", "\u00e9"},
		{"bad\xffutf8", "bad_utf8"},
		{"invoice\u202etxt.exe", "invoice_txt.exe"},
		{"\U0001F389 party.txt", "\U0001F389 party.txt"},
		{"\U0001F468\u200d\U0001F469\u200d\U0001F467 family", "\U0001F468\u200d\U0001F469\u200d\U0001F467 family"},
		{"日本語のファイル.txt", "日本語のファイル.txt"},
		{"CON" + strings.Repeat(" ", 300) + "y", "_CON"}, // truncation exposes a reserved name
	}
	for _, tt := range tests {
		got := SanitizeComponent(tt.in)
		if got != tt.want {
			t.Errorf("SanitizeComponent(%q) = %q, want %q", tt.in, got, tt.want)
		}
		checkSanitized(t, tt.in, got)
	}
}

func TestSanitizeComponentTruncation(t *testing.T) {
	tests := []struct {
		name, in, wantSuffix string
	}{
		{"ascii keeps extension", strings.Repeat("a", 300) + ".txt", ".txt"},
		{"multibyte keeps extension", strings.Repeat("é", 200) + ".jpeg", ".jpeg"},
		{"emoji keeps extension", strings.Repeat("\U0001F600", 100) + ".png", ".png"},
		{"16-byte extension kept", strings.Repeat("x", 300) + ".abcdefghijklmno", ".abcdefghijklmno"},
		{"long extension dropped", strings.Repeat("a", 250) + "." + strings.Repeat("b", 30), "bbbb"},
		{"no extension", strings.Repeat("\U0001F600", 100), "\U0001F600"},
		{"reserved and long", "CON." + strings.Repeat("x", 251), "x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SanitizeComponent(tt.in)
			if len(got) > protocol.MaxNameBytes {
				t.Fatalf("len = %d > %d", len(got), protocol.MaxNameBytes)
			}
			if len(tt.in) > protocol.MaxNameBytes && len(got) < protocol.MaxNameBytes-4 {
				t.Errorf("truncated too much: %d bytes", len(got))
			}
			if !strings.HasSuffix(got, tt.wantSuffix) {
				t.Errorf("got %q…, want suffix %q", got[max(0, len(got)-20):], tt.wantSuffix)
			}
			checkSanitized(t, tt.in, got)
		})
	}
	if got := SanitizeComponent("CON." + strings.Repeat("x", 251)); !strings.HasPrefix(got, "_CON.") {
		t.Errorf("reserved long name lost its prefix: %q", got[:10])
	}
}

// checkSanitized verifies the invariants every sanitised name must satisfy.
func checkSanitized(t *testing.T, in, got string) {
	t.Helper()
	switch {
	case got == "":
		t.Errorf("SanitizeComponent(%q) is empty", in)
	case strings.ContainsAny(got, `/\:*?"<>|`):
		t.Errorf("SanitizeComponent(%q) = %q contains a forbidden character", in, got)
	case !utf8.ValidString(got):
		t.Errorf("SanitizeComponent(%q) = %q is not valid UTF-8", in, got)
	case len(got) > protocol.MaxNameBytes:
		t.Errorf("SanitizeComponent(%q) is %d bytes", in, len(got))
	case strings.HasSuffix(got, ".") || strings.HasSuffix(got, " "):
		t.Errorf("SanitizeComponent(%q) = %q ends with a dot or space", in, got)
	case got == "." || got == "..":
		t.Errorf("SanitizeComponent(%q) = %q", in, got)
	case isReservedWindowsName(got):
		t.Errorf("SanitizeComponent(%q) = %q is reserved on Windows", in, got)
	case SanitizeComponent(got) != got:
		t.Errorf("SanitizeComponent is not idempotent for %q: %q → %q", in, got, SanitizeComponent(got))
	}
	for _, r := range got {
		if r < 0x20 || r == 0x7f {
			t.Errorf("SanitizeComponent(%q) = %q contains a control character", in, got)
		}
	}
}

func FuzzSanitizeComponent(f *testing.F) {
	for _, s := range []string{"con.txt", "a/b", "..", "\xff\xfe", "e\u0301", strings.Repeat("ü", 200) + ".txt"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { checkSanitized(t, s, SanitizeComponent(s)) })
}

func TestValidateRelPath(t *testing.T) {
	good := []string{
		"a", "a/b", "Photos/2024/img.jpg", ".bashrc", "a/.hidden", "..a", "a..", "a/...b",
		"名前/ファイル.txt", "with space/x y.txt", "con.txt", "ab:c", "x/a:b",
		strings.Repeat("a/", protocol.MaxPathDepth-1) + "a", // exactly 64 components
	}
	for _, p := range good {
		if err := ValidateRelPath(p); err != nil {
			t.Errorf("ValidateRelPath(%.40q) = %v, want nil", p, err)
		}
	}
	bad := []string{
		"", ".", "..", "../x", "a/../b", "a/..", "/abs", "/", "C:/x", "c:x", "Z:", "a//b", "a/./b", "./a",
		"a/", `a\b`, `\\server\share`, `..\x`, "a\x00b", "\xff", "a/\xc3",
		strings.Repeat("a/", protocol.MaxPathDepth) + "a", // 65 components
		strings.Repeat("a", protocol.MaxPathBytes+1),
	}
	for _, p := range bad {
		if err := ValidateRelPath(p); err == nil {
			t.Errorf("ValidateRelPath(%.40q) = nil, want error", p)
		}
	}
}

func TestIsJunk(t *testing.T) {
	for _, n := range []string{".DS_Store", ".ds_store", "._photo.jpg", "Thumbs.db", "THUMBS.DB", "desktop.ini", "Desktop.ini", ".localized"} {
		if !IsJunk(n) {
			t.Errorf("IsJunk(%q) = false", n)
		}
	}
	for _, n := range []string{"photo.jpg", ".bashrc", "_DS_Store", "Thumbs.db.txt", "desktop", "."} {
		if IsJunk(n) {
			t.Errorf("IsJunk(%q) = true", n)
		}
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestUniqueName(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a.txt", "a (1).txt", ".bashrc", "archive.tar.gz", "ARCHIVE.TAR.ZST", "noext"} {
		touch(t, filepath.Join(dir, n))
	}
	for _, d := range []string{"Photos.2024", "Hello.app", "Notes.RTFD", "My.Song.logicx", ".app"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name  string
		isDir bool
		taken []string
		want  string
	}{
		{"new.txt", false, nil, "new.txt"},
		{"a.txt", false, nil, "a (2).txt"},
		{".bashrc", false, nil, ".bashrc (1)"},
		{"archive.tar.gz", false, nil, "archive (1).tar.gz"},
		{"ARCHIVE.TAR.ZST", false, nil, "ARCHIVE (1).TAR.ZST"},
		{"noext", false, nil, "noext (1)"},
		{"Photos.2024", true, nil, "Photos.2024 (1)"},
		{"Hello.app", true, nil, "Hello (1).app"},
		{"Notes.RTFD", true, nil, "Notes (1).RTFD"},
		{"My.Song.logicx", true, nil, "My.Song (1).logicx"},
		{".app", true, nil, ".app (1)"},
		{"Photos.2024", false, nil, "Photos (1).2024"},
		{"free.txt", false, []string{"free.txt"}, "free (1).txt"},
		{"free.txt", false, []string{"free.txt", "free (1).txt"}, "free (2).txt"},
	}
	for _, tt := range tests {
		taken := func(n string) bool { return slices.Contains(tt.taken, n) }
		got, err := UniqueName(dir, tt.name, tt.isDir, taken)
		if err != nil || got != tt.want {
			t.Errorf("UniqueName(%q, dir=%v) = %q, %v; want %q", tt.name, tt.isDir, got, err, tt.want)
		}
	}
	if got, err := UniqueName(dir, "nil.txt", false, nil); err != nil || got != "nil.txt" {
		t.Errorf("nil taken: %q, %v", got, err)
	}

	// Long names stay within the limit when numbered.
	longName := strings.Repeat("é", 125) + ".txt" // 254 bytes
	touch(t, filepath.Join(dir, longName))
	got, err := UniqueName(dir, longName, false, nil)
	if err != nil || len(got) > protocol.MaxNameBytes || !strings.HasSuffix(got, " (1).txt") || !utf8.ValidString(got) {
		t.Errorf("long name: %q (%d bytes), %v", got, len(got), err)
	}

	// Case-insensitive filesystems are respected through Lstat.
	if caseInsensitive(t, dir) {
		got, err := UniqueName(dir, "A.TXT", false, nil)
		if err != nil || got != "A (2).TXT" {
			t.Errorf("case-insensitive: %q, %v", got, err)
		}
	}

	// Gives up eventually.
	_, err = UniqueName(dir, "x", false, func(string) bool { return true })
	if err == nil {
		t.Error("expected an error when every name is taken")
	}
}

func caseInsensitive(t *testing.T, dir string) bool {
	p := filepath.Join(dir, "CaseProbe")
	touch(t, p)
	defer os.Remove(p)
	_, err := os.Lstat(filepath.Join(dir, "caseprobe"))
	return err == nil
}

func TestTreeResolver(t *testing.T) {
	root := t.TempDir()
	tr := NewTreeResolver(root)
	type step struct {
		path  string
		isDir bool
		want  string // slash path relative to root
	}
	steps := []step{
		{"Photos", true, "Photos"},
		{"Photos/a.jpg", false, "Photos/a.jpg"},
		{"photos/b.jpg", false, "photos (1)/b.jpg"},       // differs only by case → separate folder
		{"Photos/sub/c.jpg", false, "Photos/sub/c.jpg"},   // memoised parent
		{"Photos/sub", true, "Photos/sub"},                // dir entry after its children
		{"ab:c.txt", false, "ab_c.txt"},                   // sanitised
		{"ab_c.txt", false, "ab_c (1).txt"},               // collides after sanitising
		{"AB_C.TXT", false, "AB_C (2).TXT"},               // collides case-insensitively
		{"x", false, "x"},                                 // file …
		{"x/y.txt", false, "x (1)/y.txt"},                 // … then a folder with the same name
		{"d", true, "d"},                                  // folder …
		{"d", false, "d (1)"},                             // … then a file with the same name
		{"con.txt", false, "_con.txt"},                    // reserved name
		{"dup.txt", false, "dup.txt"},                     // duplicate manifest entries
		{"dup.txt", false, "dup (1).txt"},                 //
		{"deep/er/est/f.txt", false, "deep/er/est/f.txt"}, //
	}
	for _, s := range steps {
		got, err := tr.Resolve(s.path, s.isDir)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", s.path, err)
		}
		want := filepath.Join(root, filepath.FromSlash(s.want))
		if got != want {
			t.Errorf("Resolve(%q) = %q, want %q", s.path, got, want)
		}
		if !strings.HasPrefix(got, root+string(filepath.Separator)) {
			t.Errorf("Resolve(%q) = %q escapes the root", s.path, got)
		}
		if s.isDir {
			if fi, err := os.Lstat(got); err != nil || !fi.IsDir() {
				t.Errorf("Resolve(%q, dir) did not create the folder", s.path)
			}
		} else {
			if fi, err := os.Lstat(filepath.Dir(got)); err != nil || !fi.IsDir() {
				t.Errorf("Resolve(%q) did not create the parent", s.path)
			}
			if _, err := os.Lstat(got); err == nil {
				t.Errorf("Resolve(%q) created the file", s.path)
			} else {
				touch(t, got) // like the receive pipeline
			}
		}
	}
	wantTop := []string{"Photos", "photos (1)", "ab_c.txt", "ab_c (1).txt", "AB_C (2).TXT", "x", "x (1)", "d", "d (1)", "_con.txt", "dup.txt", "dup (1).txt", "deep"}
	if got := tr.TopLevel(); !slices.Equal(got, wantTop) {
		t.Errorf("TopLevel = %q\nwant      %q", got, wantTop)
	}

	for _, bad := range []string{"../x", "a/../../x", "/etc/passwd", "C:/x", `a\b`, "a//b", ""} {
		if p, err := tr.Resolve(bad, false); err == nil {
			t.Errorf("Resolve(%q) = %q, want error", bad, p)
		}
	}
}

func TestTreeResolverSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "evil")); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "target.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "f.txt")); err != nil {
		t.Fatal(err)
	}
	tr := NewTreeResolver(root)

	p, err := tr.Resolve("evil/x.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "evil (1)", "x.txt"); p != want {
		t.Errorf("planted dir symlink: got %q, want %q", p, want)
	}
	if fi, err := os.Lstat(filepath.Dir(p)); err != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		t.Errorf("parent of %q is not a plain directory", p)
	}
	p, err = tr.Resolve("evil", true)
	if err != nil || p != filepath.Join(root, "evil (1)") {
		t.Errorf("Resolve(evil, dir) = %q, %v", p, err)
	}
	p, err = tr.Resolve("f.txt", false)
	if err != nil || p != filepath.Join(root, "f (1).txt") {
		t.Errorf("planted file symlink: got %q, %v", p, err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 1 {
		t.Errorf("something was created outside the root: %v", entries)
	}

	// A symlink appearing where the resolver creates a folder (after its uniqueness
	// check) is refused; an existing plain folder is accepted.
	if err := os.Symlink(outside, filepath.Join(root, "late")); err != nil {
		t.Fatal(err)
	}
	if err := mkdirPlain(filepath.Join(root, "late")); err == nil {
		t.Error("mkdir over a symlink was accepted")
	}
	if err := os.Mkdir(filepath.Join(root, "late2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := mkdirPlain(filepath.Join(root, "late2")); err != nil {
		t.Errorf("mkdir over an existing plain directory: %v", err)
	}
}

func TestCollectSources(t *testing.T) {
	base := t.TempDir()
	photos := filepath.Join(base, "Photos")
	write := func(rel, content string, mode os.FileMode) string {
		p := filepath.Join(base, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("Photos/a.jpg", "aaaa", 0o644)
	write("Photos/sub/b.txt", "bb", 0o644)
	write("Photos/.DS_Store", "junk", 0o644)
	write("Photos/._a.jpg", "junk", 0o644)
	write("Photos/Thumbs.db", "junk", 0o644)
	script := write("Photos/run.sh", "#!/bin/sh\n", 0o755)
	if err := os.Mkdir(filepath.Join(photos, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := write("elsewhere/target.txt", "target-content", 0o644)
	symlinks := runtime.GOOS != "windows"
	if symlinks {
		if err := os.Symlink(target, filepath.Join(photos, "link.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(base, "elsewhere"), filepath.Join(photos, "dirlink")); err != nil {
			t.Fatal(err)
		}
	}
	mtime := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(photos, "a.jpg"), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	single := write("x/notes.txt", "n", 0o644)
	dup := write("y/notes.txt", "nn", 0o644)

	srcs, err := CollectSources([]string{photos, single, dup})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range srcs {
		got = append(got, s.Entry.Path)
		if s.Entry.Dir != (s.AbsPath == "") {
			t.Errorf("%s: Dir=%v AbsPath=%q", s.Entry.Path, s.Entry.Dir, s.AbsPath)
		}
		if s.AbsPath != "" && !filepath.IsAbs(s.AbsPath) {
			t.Errorf("%s: AbsPath %q is not absolute", s.Entry.Path, s.AbsPath)
		}
	}
	want := []string{"Photos", "Photos/a.jpg", "Photos/empty"}
	if symlinks {
		want = append(want, "Photos/link.txt")
	}
	want = append(want, "Photos/run.sh", "Photos/sub", "Photos/sub/b.txt", "notes.txt", "notes (1).txt")
	if !slices.Equal(got, want) {
		t.Fatalf("paths = %q\nwant    %q", got, want)
	}
	byPath := map[string]Source{}
	for _, s := range srcs {
		byPath[s.Entry.Path] = s
	}
	if e := byPath["Photos/a.jpg"].Entry; e.Size != 4 || e.ModTime != mtime.UnixMilli() || e.Exec {
		t.Errorf("a.jpg entry = %+v", e)
	}
	if runtime.GOOS != "windows" && !byPath["Photos/run.sh"].Entry.Exec {
		t.Error("run.sh should be executable")
	}
	if byPath["Photos/run.sh"].AbsPath != script {
		t.Errorf("run.sh AbsPath = %q", byPath["Photos/run.sh"].AbsPath)
	}
	if symlinks {
		if e := byPath["Photos/link.txt"].Entry; e.Size != int64(len("target-content")) {
			t.Errorf("file symlink not followed: %+v", e)
		}
	}
	if e := byPath["notes (1).txt"]; e.Entry.Size != 2 || e.AbsPath != dup {
		t.Errorf("duplicate top-level name: %+v", e)
	}

	// Summaries of what CollectSources produced.
	var entries []protocol.FileEntry
	for _, s := range srcs {
		entries = append(entries, s.Entry)
	}
	items := Summarize(entries)
	wantFiles := 3
	wantSize := int64(4 + 2 + len("#!/bin/sh\n"))
	if symlinks {
		wantFiles++
		wantSize += int64(len("target-content"))
	}
	if len(items) != 3 || items[0] != (protocol.ItemSummary{Name: "Photos", Size: wantSize, Dir: true, Files: wantFiles}) {
		t.Errorf("Summarize = %+v", items)
	}

	// DirSize counts the same things.
	size, files, err := DirSize(photos)
	if err != nil || size != wantSize || files != wantFiles {
		t.Errorf("DirSize = %d, %d, %v; want %d, %d", size, files, err, wantSize, wantFiles)
	}
	if size, files, err := DirSize(single); err != nil || size != 1 || files != 1 {
		t.Errorf("DirSize(file) = %d, %d, %v", size, files, err)
	}

	// Errors.
	if _, err := CollectSources([]string{filepath.Join(base, "missing")}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing path: %v", err)
	}
	junkOnly := filepath.Join(base, "junkonly")
	write("junkonly/.DS_Store", "x", 0o644)
	if _, err := CollectSources([]string{filepath.Join(junkOnly, ".DS_Store")}); err == nil {
		t.Error("only junk: expected an error")
	}
	if srcs, err := CollectSources([]string{junkOnly}); err != nil || len(srcs) != 1 || !srcs[0].Entry.Dir {
		t.Errorf("folder with only junk should still send the (empty) folder: %+v, %v", srcs, err)
	}
	if _, err := CollectSources(nil); err == nil {
		t.Error("no paths: expected an error")
	}
}

func TestSummarize(t *testing.T) {
	if got := Summarize(nil); got == nil || len(got) != 0 {
		t.Errorf("Summarize(nil) = %#v, want empty non-nil", got)
	}
	got := Summarize([]protocol.FileEntry{
		{Path: "a.txt", Size: 10},
		{Path: "D", Dir: true},
		{Path: "D/x", Size: 5},
		{Path: "D/y", Dir: true},
		{Path: "D/y/z", Size: 7},
		{Path: "E/f", Size: 1}, // parent without its own entry
		{Path: "Empty", Dir: true},
		{Path: "zero", Size: 0},
	})
	want := []protocol.ItemSummary{
		{Name: "a.txt", Size: 10, Files: 1},
		{Name: "D", Size: 12, Dir: true, Files: 2},
		{Name: "E", Size: 1, Dir: true, Files: 1},
		{Name: "Empty", Dir: true},
		{Name: "zero", Files: 1},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Summarize = %+v\nwant %+v", got, want)
	}
}

func TestFreeSpace(t *testing.T) {
	dir := t.TempDir()
	free, err := FreeSpace(dir)
	if err != nil || free == 0 {
		t.Fatalf("FreeSpace = %d, %v", free, err)
	}
	// A folder that does not exist yet uses its nearest existing ancestor.
	free2, err := FreeSpace(filepath.Join(dir, "not", "yet"))
	if err != nil || free2 == 0 {
		t.Fatalf("FreeSpace(missing) = %d, %v", free2, err)
	}
	if _, err := FreeSpace(""); err == nil {
		t.Error("FreeSpace(\"\") should fail")
	}
}
