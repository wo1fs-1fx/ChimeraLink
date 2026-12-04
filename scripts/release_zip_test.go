//go:build darwin

package scripts

import (
	"archive/zip"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestReleaseZipCarriesNothingAboutThisMac: ChimeraLink-macOS.zip is published, so
// build.sh zips the app with releaseZipFlags and TZ=UTC. The zip then has no "._"
// entries carrying the build Mac's extended attributes (com.apple.provenance and the
// like), and its DOS times are UTC, so they don't reveal the build Mac's time zone next
// to the UTC times ditto also stores.
func TestReleaseZipCarriesNothingAboutThisMac(t *testing.T) {
	for _, tool := range []string{"swiftc", "lipo", "codesign", "iconutil", "ditto"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s: build.sh only zips the app where it can build it", tool)
		}
	}
	out := filepath.Join(t.TempDir(), "dist")
	text := dryRun(t, fakeGo(t), "--skip-tests", "--out", out)
	want := "$ env TZ=UTC ditto " + strings.Join(releaseZipFlags, " ") + " " +
		out + "/ChimeraLink.app " + out + "/ChimeraLink-macOS.zip\n"
	if !strings.Contains(text, want) {
		t.Errorf("build.sh doesn't zip the app with %q:\n%s", want, text)
	}

	// Zipped that way, an app whose files carry an extended attribute.
	app := writeApp(t, t.TempDir(), "2.0.0-zip")
	exe := filepath.Join(app, "Contents", "MacOS", "ChimeraLink")
	if err := unix.Setxattr(exe, "engineering.chimera.link.test", []byte("this Mac"), 0); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ChimeraLink-macOS.zip")
	zipApp(t, app, path)
	r, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if len(r.File) == 0 {
		t.Fatal("the zip is empty")
	}
	for _, f := range r.File {
		if strings.HasPrefix(filepath.Base(f.Name), "._") || strings.HasPrefix(f.Name, "__MACOSX/") {
			t.Errorf("the zip carries extended attributes: %s", f.Name)
		}
		// With Unix times stored next to the DOS ones, archive/zip gives Modified the
		// zone of their difference (rounded to 15 minutes); UTC means none are stored.
		if f.Modified.Location() == time.UTC {
			continue
		}
		if _, offset := f.Modified.Zone(); offset != 0 {
			t.Errorf("%s: its DOS time is %v off its UTC time, which shows the build Mac's time zone",
				f.Name, time.Duration(offset)*time.Second)
		}
	}
}
