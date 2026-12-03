package protocol

import (
	"strings"
	"testing"
)

// TestSASVectors: the verification commitment and code follow their definitions
// exactly (the expected values were computed independently with Python's hashlib).
func TestSASVectors(t *testing.T) {
	sender, receiver := strings.Repeat("aa", 32), strings.Repeat("bb", 32)
	ns, nr := strings.Repeat("11", 32), strings.Repeat("22", 32)
	if got := SASCommitment(ns); got != "823472a874ac763c52a89bc6b95e789ff345c1d5585dcc9094f605c1baad81de" {
		t.Errorf("SASCommitment = %s", got)
	}
	if got := SASCode(sender, receiver, ns, nr); got != "672 916" {
		t.Errorf("SASCode = %q", got)
	}
	// The roles matter: swapping sender and receiver gives another code.
	if got := SASCode(receiver, sender, ns, nr); got != "710 238" {
		t.Errorf("SASCode with the roles swapped = %q", got)
	}
	// Zero-padded to 6 digits.
	if got := SASCode(sender, receiver, ns, strings.Repeat("0", 62)+"ad"); got != "000 493" {
		t.Errorf("SASCode = %q, want 000 493", got)
	}
}

func TestSASNonces(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		n := NewSASNonce()
		if !ValidSASValue(n) || seen[n] {
			t.Fatalf("nonce %q (seen before: %v)", n, seen[n])
		}
		seen[n] = true
		if c := SASCommitment(n); !ValidSASValue(c) || c == n {
			t.Fatalf("commitment %q", c)
		}
	}
	for _, s := range []string{"", "abc", strings.Repeat("A", 64), strings.Repeat("g", 64), strings.Repeat("a", 63), strings.Repeat("a", 65), " " + strings.Repeat("a", 63)} {
		if ValidSASValue(s) {
			t.Errorf("ValidSASValue(%q)", s)
		}
	}
}

// TestFingerprint: the first 20 hex characters of the device ID (80 bits), uppercase,
// in 5 groups of 4; "" for an ID that is too short or isn't hex, without panicking on
// characters whose uppercase form has another length.
func TestFingerprint(t *testing.T) {
	id := "48b3dffc1a2b3c4d9e8f" + strings.Repeat("0", 44)
	if got := Fingerprint(id); got != "48B3 DFFC 1A2B 3C4D 9E8F" {
		t.Errorf("Fingerprint = %q, want 48B3 DFFC 1A2B 3C4D 9E8F", got)
	}
	if fingerprintHexChars*4 != 80 {
		t.Errorf("a fingerprint holds %d bits, want 80", fingerprintHexChars*4)
	}
	if got := Fingerprint(strings.ToUpper(id)); got != "48B3 DFFC 1A2B 3C4D 9E8F" {
		t.Errorf("Fingerprint of an uppercase ID = %q", got)
	}
	if got := Fingerprint(id[:20]); got != "48B3 DFFC 1A2B 3C4D 9E8F" {
		t.Errorf("Fingerprint of the first 20 characters = %q", got)
	}
	for _, bad := range []string{"", "48b3", id[:16], id[:19], "48b3dffc1a2b3c4d9e8g" + strings.Repeat("0", 44),
		strings.Repeat("ı", 32), "48b3 dffc 1a2b 3c4d 9e8f"} {
		if got := Fingerprint(bad); got != "" {
			t.Errorf("Fingerprint(%q) = %q, want \"\"", bad, got)
		}
	}
}

func TestValidIDs(t *testing.T) {
	if !ValidID(NewID()) || ValidID(strings.Repeat("A", 32)) || ValidID("abc") {
		t.Error("ValidID")
	}
	if !ValidDeviceID(strings.Repeat("0f", 32)) || ValidDeviceID(strings.Repeat("0F", 32)) || ValidDeviceID(NewID()) {
		t.Error("ValidDeviceID")
	}
	if p := TransferSASPath("abc"); p != "/api/v1/transfers/abc/sas" {
		t.Errorf("TransferSASPath = %q", p)
	}
}
