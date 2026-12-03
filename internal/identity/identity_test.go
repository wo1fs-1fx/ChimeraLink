package identity

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"chimeralink/internal/protocol"
)

func TestLoadOrCreateAndReload(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config", "ChimeraLink")
	id1, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !protocol.ValidDeviceID(id1.ID) {
		t.Fatalf("ID %q is not 64 lowercase hex characters", id1.ID)
	}
	leaf := id1.Certificate.Leaf
	if leaf == nil {
		t.Fatal("Leaf is not populated")
	}
	if got := FingerprintCert(leaf); got != id1.ID {
		t.Errorf("ID %s != FingerprintCert %s", id1.ID, got)
	}
	if want := "ChimeraLink " + id1.ID[:8]; leaf.Subject.CommonName != want {
		t.Errorf("CN = %q, want %q", leaf.Subject.CommonName, want)
	}
	key, ok := id1.Certificate.PrivateKey.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		t.Errorf("private key is %T, want ECDSA P-256", id1.Certificate.PrivateKey)
	}
	now := time.Now()
	if leaf.NotBefore.After(now.Add(-23*time.Hour)) || leaf.NotAfter.Before(now.AddDate(19, 11, 0)) {
		t.Errorf("validity %v – %v", leaf.NotBefore, leaf.NotAfter)
	}
	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 ||
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageServerAuth) ||
		!slices.Contains(leaf.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		t.Errorf("key usage %v / %v", leaf.KeyUsage, leaf.ExtKeyUsage)
	}
	if leaf.SerialNumber.Sign() <= 0 || leaf.SerialNumber.BitLen() > 128 {
		t.Errorf("serial %v", leaf.SerialNumber)
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, "identity.pem"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("identity.pem mode %v, want 0600", fi.Mode().Perm())
		}
		di, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if di.Mode().Perm() != 0o700 {
			t.Errorf("config dir mode %v, want 0700", di.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("unexpected files in the config dir: %v", entries)
	}

	id2, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if id2.ID != id1.ID {
		t.Errorf("reload changed the ID: %s → %s", id1.ID, id2.ID)
	}
	if id2.Certificate.Leaf == nil || !id2.Certificate.Leaf.Equal(leaf) {
		t.Error("reload returned a different certificate")
	}
}

func TestLoadOrCreateRecoversFromCorruption(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "identity.pem")
	cases := map[string][]byte{
		"garbage":    []byte("this is not PEM"),
		"empty":      {},
		"cert only":  nil, // filled below
		"mismatched": nil, // filled below
	}
	// A certificate whose key belongs to a different identity.
	a, err := LoadOrCreate(filepath.Join(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreate(filepath.Join(dir, "b"))
	if err != nil {
		t.Fatal(err)
	}
	aPEM, _ := os.ReadFile(filepath.Join(dir, "a", "identity.pem"))
	bPEM, _ := os.ReadFile(filepath.Join(dir, "b", "identity.pem"))
	cases["cert only"] = certBlock(t, aPEM)
	cases["mismatched"] = append(keyBlock(t, aPEM), certBlock(t, bPEM)...)

	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			id, err := LoadOrCreate(dir)
			if err != nil {
				t.Fatal(err)
			}
			if id.ID == a.ID || id.ID == b.ID {
				t.Error("corrupt file was accepted")
			}
			bad, err := os.ReadFile(path + ".bad")
			if err != nil || string(bad) != string(content) {
				t.Errorf("identity.pem.bad = %q, %v", bad, err)
			}
			again, err := LoadOrCreate(dir)
			if err != nil || again.ID != id.ID {
				t.Errorf("new identity not persisted: %v", err)
			}
		})
	}
}

func certBlock(t *testing.T, pemData []byte) []byte { return block(t, pemData, "CERTIFICATE") }
func keyBlock(t *testing.T, pemData []byte) []byte  { return block(t, pemData, "PRIVATE KEY") }

// block returns the PEM encoding of the first block of type typ in pemData.
func block(t *testing.T, pemData []byte, typ string) []byte {
	t.Helper()
	for rest := pemData; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			t.Fatalf("no %s block", typ)
		}
		if b.Type == typ {
			return pem.EncodeToMemory(b)
		}
	}
}

func TestFingerprints(t *testing.T) {
	id, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	der := id.Certificate.Certificate[0]
	fp, err := FingerprintDER(der)
	if err != nil {
		t.Fatal(err)
	}
	if fp != FingerprintCert(id.Certificate.Leaf) || fp != id.ID {
		t.Errorf("FingerprintDER %s, FingerprintCert %s, ID %s", fp, FingerprintCert(id.Certificate.Leaf), id.ID)
	}
	if _, err := FingerprintDER([]byte("junk")); err == nil {
		t.Error("FingerprintDER(junk) succeeded")
	}
	if FingerprintCert(nil) != "" {
		t.Error("FingerprintCert(nil) should be empty")
	}
}

func TestShortID(t *testing.T) {
	tests := map[string]string{
		"abcdef0123456789":                        "ABCD-EF01",
		"4f2a9c1b" + "00000000000000000000000000": "4F2A-9C1B",
		"abcdef01": "ABCD-EF01",
		"abc":      "abc",
		"":         "",
		"ééééé":    "ééééé",
	}
	for in, want := range tests {
		if got := ShortID(in); got != want {
			t.Errorf("ShortID(%q) = %q, want %q", in, got, want)
		}
	}
}
