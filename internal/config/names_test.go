package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLooksLikeDeviceID: names that look like device IDs or short IDs.
func TestLooksLikeDeviceID(t *testing.T) {
	for _, name := range []string{
		"6178-89A9", "617889a9", " 6178-89a9 ", "DEADBEEF", "abcd-ef01234567",
		strings.Repeat("ab", 32), strings.ToUpper(strings.Repeat("ab", 32)), "1234-" + strings.Repeat("5", 64),
	} {
		if !LooksLikeDeviceID(name) {
			t.Errorf("LooksLikeDeviceID(%q) = false", name)
		}
	}
	for _, name := range []string{
		"", "Gaming PC", "Desk 6178-89A9", "6178-89A9 laptop", "cafe", "beef1", "abc-defg1", "6178_89A9",
		"6178--89A9", "61-7889A9", "6178-89A", "1234-" + strings.Repeat("5", 65), "6178-89A9\u00a0x", "ＡＢＣＤ-1234",
	} {
		if LooksLikeDeviceID(name) {
			t.Errorf("LooksLikeDeviceID(%q) = true", name)
		}
	}
}

// TestRenameTrusted: trusted names follow renames.
func TestRenameTrusted(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir, testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Trust(TrustedDevice{ID: idA, Name: "MacBook Pro"}); err != nil {
		t.Fatal(err)
	}
	var notified int
	st.OnChange(func(old, cur Settings) { notified++ })
	path := filepath.Join(dir, FileName)
	before, _ := os.ReadFile(path)

	// Unchanged names, untrusted IDs and names that clean to nothing write nothing.
	for _, names := range []map[string]string{
		nil,
		{idA: "MacBook Pro"},
		{idA: " MacBook Pro\u200f "},
		{idB: "MacBook Pro"},
		{idA: " \x00 "},
	} {
		if changed, err := st.RenameTrusted(names); changed || err != nil {
			t.Fatalf("RenameTrusted(%q) = %v, %v", names, changed, err)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) || notified != 0 {
		t.Fatalf("config.json was written (%d notifications)", notified)
	}

	changed, err := st.RenameTrusted(map[string]string{strings.ToUpper(idA): "Morgan's MacBook Pro", idB: "Lookalike"})
	if !changed || err != nil {
		t.Fatalf("rename = %v, %v", changed, err)
	}
	s := st.Get()
	if len(s.TrustedDevices) != 1 || s.TrustedDevices[0].Name != "Morgan's MacBook Pro" || s.TrustedDevices[0].ID != idA {
		t.Fatalf("trusted = %+v", s.TrustedDevices)
	}
	if notified != 1 {
		t.Fatalf("%d change notifications, want 1", notified)
	}
	re, err := OpenReadOnly(dir, testDefaults(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := re.Get().TrustedDevices; len(got) != 1 || got[0].Name != "Morgan's MacBook Pro" {
		t.Fatalf("not saved: %+v", got)
	}
	// Overlong names are cut like every stored name.
	if _, err := st.RenameTrusted(map[string]string{idA: strings.Repeat("x", 100)}); err != nil {
		t.Fatal(err)
	}
	if n := st.Get().TrustedDevices[0].Name; n != strings.Repeat("x", 64) {
		t.Fatalf("name = %q", n)
	}
}
