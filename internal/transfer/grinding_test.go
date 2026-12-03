package transfer

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chimeralink/internal/identity"
	"chimeralink/internal/protocol"
)

// Earlier versions showed a verification code of the device pair: 6 digits computed
// from the two device IDs alone. Device IDs are public (every signed announcement
// carries the key), so anyone could search keys offline until such a code matched
// whatever it needed: an impostor's code with the receiver equal to the real
// device's, or, for a device in the middle, two fake identities whose codes with each
// side collide. These tests run those attacks against the code of a transfer
// (protocol.SASCode), which the keys can no longer steer.

// legacyPairCode is the code of the device pair that earlier versions showed.
func legacyPairCode(a, b string) string {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if a > b {
		a, b = b, a
	}
	sum := sha256.Sum256([]byte("chimeralink-verify-v1\x00" + a + "\x00" + b))
	s := fmt.Sprintf("%06d", binary.BigEndian.Uint64(sum[:8])%1000000)
	return s[:3] + " " + s[3:]
}

// testKey derives a P-256 key from label, so tests get the same devices every run
// (false for the rare label whose hash is not a valid key).
func testKey(label string) (*ecdh.PrivateKey, bool) {
	sum := sha256.Sum256([]byte("chimeralink-test-device\n" + label))
	k, err := ecdh.P256().NewPrivateKey(sum[:])
	return k, err == nil
}

// p256SPKIPrefix is the DER SubjectPublicKeyInfo of a P-256 key up to its point.
var p256SPKIPrefix, _ = hex.DecodeString("3059301306072a8648ce3d020106082a8648ce3d030107034200")

// testDeviceID is the device ID of a key (SHA-256 of its SubjectPublicKeyInfo), cheap
// enough for a search.
func testDeviceID(k *ecdh.PrivateKey) string {
	h := sha256.New()
	h.Write(p256SPKIPrefix)
	h.Write(k.PublicKey().Bytes())
	return hex.EncodeToString(h.Sum(nil))
}

// seededIdentity makes the key of label a ChimeraLink identity (as identity.LoadOrCreate
// creates one) and loads it with identity.LoadOrCreate.
func seededIdentity(t *testing.T, label string) *identity.Identity {
	t.Helper()
	k, ok := testKey(label)
	if !ok {
		t.Fatalf("no key for %q", label)
	}
	p8, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(p8)
	if err != nil {
		t.Fatal(err)
	}
	key := parsed.(*ecdsa.PrivateKey)
	id := testDeviceID(k)
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ChimeraLink " + id[:8]},
		NotBefore:             time.Now().Add(-24 * time.Hour),
		NotAfter:              time.Now().AddDate(20, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_ = pem.Encode(&buf, &pem.Block{Type: "PRIVATE KEY", Bytes: p8})
	_ = pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: cert})
	dir := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "identity.pem"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	ident, err := identity.LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ident.ID != id {
		t.Fatalf("identity %s, want %s", ident.ID, id)
	}
	return ident
}

// grindNonce searches, on every CPU, a sender nonce that gives the code target for a
// transfer from senderID to receiverID whose receiver nonce is theirs: what a sender
// would do to steer the code if it knew the receiver's nonce (about a million tries).
func grindNonce(t *testing.T, senderID, receiverID, theirs, target string) string {
	t.Helper()
	want, err := strconv.ParseUint(strings.ReplaceAll(target, " ", ""), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "chimeralink-sas-v1\n" + senderID + "\n" + receiverID + "\n"
	var found atomic.Pointer[string]
	var tried atomic.Int64
	var wg sync.WaitGroup
	for w := range runtime.NumCPU() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := []byte(prefix + strings.Repeat("0", 64) + "\n" + theirs)
			var raw [32]byte
			raw[0] = byte(w)
			for i := uint64(0); found.Load() == nil && tried.Add(1) < 200_000_000; i++ {
				binary.BigEndian.PutUint64(raw[24:], i)
				hex.Encode(buf[len(prefix):], raw[:])
				if sum := sha256.Sum256(buf); binary.BigEndian.Uint64(sum[:8])%1000000 == want {
					nonce := string(buf[len(prefix) : len(prefix)+64])
					found.CompareAndSwap(nil, &nonce)
				}
			}
		}()
	}
	wg.Wait()
	if found.Load() == nil {
		t.Fatal("no nonce found")
	}
	t.Logf("ground a nonce for code %s in %d tries", target, tried.Load())
	return *found.Load()
}

// TestGroundImpostorKeyGetsNoMatchingCode: a stranger copies the Mac's name and uses a
// key ground (offline, in about 124,000 keys) so that its old pair code with the
// laptop equals the real Mac's. While the user sends from the real Mac, the
// impostor's own prompt shows another code than the Mac's screen; and a nonce ground
// to give the Mac's code can't work, because the laptop gives its nonce only after
// the impostor's nonce arrived and the prompt shows the resulting code.
func TestGroundImpostorKeyGetsNoMatchingCode(t *testing.T) {
	tn := newNet(t)
	mac := tn.addWith("Morgan's MacBook Pro", seededIdentity(t, "mac"))
	laptop := tn.addWith("linux-laptop", seededIdentity(t, "laptop"))
	impostorID := seededIdentity(t, "impostor-124193") // the first label that matches
	oldCode := legacyPairCode(mac.id.ID, laptop.id.ID)
	if got := legacyPairCode(laptop.id.ID, impostorID.ID); got != oldCode {
		t.Fatalf("the ground key's old pair code is %s, the Mac's %s", got, oldCode)
	}
	impostor := tn.addWith("Morgan's MacBook Pro", impostorID)

	// The user sends from the real Mac: the Mac and the laptop's prompt show one code.
	f := writeTestFile(t, filepath.Join(mac.root, "src", "notes.txt"), []byte("hi"), 0o644, time.Time{})
	real, err := mac.m.SendPaths(laptop.id.ID, []string{f})
	if err != nil {
		t.Fatal(err)
	}
	laptop.waitState(t, real, StatePending)
	macShows := mac.waitCode(t, real).VerifyCode
	if s, _ := laptop.m.Get(real); s.VerifyCode != macShows {
		t.Fatalf("the real Mac's prompt shows %q, the Mac %q", s.VerifyCode, macShows)
	}

	// The impostor offers at the same time and plays by the rules: its prompt carries
	// the Mac's name but not the Mac's code.
	payload := writeTestFile(t, filepath.Join(impostor.root, "src", "Invoice.pdf.command"), []byte("#!/bin/sh\necho hi\n"), 0o755, time.Time{})
	evil, err := impostor.m.SendPaths(laptop.id.ID, []string{payload})
	if err != nil {
		t.Fatal(err)
	}
	s := laptop.waitState(t, evil, StatePending)
	if s.Peer.Name != mac.name || s.VerifyCode == "" || s.VerifyCode == macShows || s.VerifyCode == oldCode {
		t.Errorf("the impostor's prompt %q shows %q; the Mac shows %q (old pair code %s)", s.Peer.Name, s.VerifyCode, macShows, oldCode)
	}
	if err := laptop.m.Decline(evil); err != nil {
		t.Fatal(err)
	}

	// It can't steer its code: before it reveals a nonce it gets only the laptop's
	// commitment, which says nothing about the laptop's nonce, so a nonce ground for the
	// Mac's code against its best guess of the laptop's nonce gives a random code. The
	// laptop shows that code in a prompt before the impostor learns it.
	offer := validOffer(impostor, []protocol.FileEntry{{Path: "Invoice.pdf.command", Size: 18}})
	ch := rawOffer(impostor, laptop, offer)
	commit := receiverCommitment(t, impostor, laptop, offer.TransferID)
	guess := protocol.NewSASNonce()
	ground := grindNonce(t, impostor.id.ID, laptop.id.ID, guess, macShows)
	theirs, err := impostor.client.RevealSAS(context.Background(), laptop.addr(), laptop.id.ID, offer.TransferID, ground)
	if err != nil || protocol.SASCommitment(theirs) != commit {
		t.Fatalf("reveal: %q %v", theirs, err)
	}
	s, _ = laptop.m.Get(offer.TransferID)
	if want := protocol.SASCode(impostor.id.ID, laptop.id.ID, ground, theirs); s.State != StatePending || s.VerifyCode != want || s.VerifyCode == macShows {
		t.Errorf("the steered prompt: %s %q (want %q, the Mac shows %q)", s.State, s.VerifyCode, want, macShows)
	}
	if err := laptop.m.Decline(offer.TransferID); err != nil {
		t.Fatal(err)
	}
	if r := answer(t, ch); r.Status != protocol.StatusDeclined {
		t.Errorf("the steered offer was answered %+v", r)
	}

	// The real transfer goes through.
	if err := laptop.m.Accept(real, false); err != nil {
		t.Fatal(err)
	}
	if s := mac.waitTerminal(t, real); s.State != StateDone {
		t.Errorf("the real transfer: %s %q", s.State, s.Reason)
	}
}

// birthdayPair searches derived keys until two of them collide in the old pair codes,
// code(a, x) == code(b, y): what a device in the middle needed, in about a thousand
// keys. It returns the labels of x and y and how many keys it tried.
func birthdayPair(t *testing.T, a, b string) (x, y string, tried int) {
	t.Helper()
	byA, byB := map[string]string{}, map[string]string{}
	for i := 0; i < 1_000_000; i++ {
		label := "relay-" + strconv.Itoa(i)
		k, ok := testKey(label)
		if !ok {
			continue
		}
		id := testDeviceID(k)
		ca, cb := legacyPairCode(a, id), legacyPairCode(b, id)
		switch {
		case byB[ca] != "":
			return label, byB[ca], i + 1
		case byA[cb] != "":
			return byA[cb], label, i + 1
		}
		byA[ca], byB[cb] = label, label
	}
	t.Fatal("no collision")
	return "", "", 0
}

// TestBirthdayRelayGetsNoMatchingCodes: a device in the middle with two fake
// identities whose old pair codes collide, code(Mac, fake laptop) == code(laptop, fake
// Mac), answers for the laptop and relays to it as the Mac. The Mac's screen (its
// transfer to the fake laptop) and the laptop's prompt (the fake Mac's offer) now show
// different codes.
func TestBirthdayRelayGetsNoMatchingCodes(t *testing.T) {
	tn := newNet(t)
	mac := tn.addWith("Morgan's MacBook Pro", seededIdentity(t, "mac"))
	laptop := tn.addWith("linux-laptop", seededIdentity(t, "laptop"))
	lx, ly, tried := birthdayPair(t, mac.id.ID, laptop.id.ID)
	fakeLaptopID, fakeMacID := seededIdentity(t, lx), seededIdentity(t, ly)
	if legacyPairCode(mac.id.ID, fakeLaptopID.ID) != legacyPairCode(laptop.id.ID, fakeMacID.ID) {
		t.Fatal("the birthday search found no collision")
	}
	t.Logf("old pair codes collide after %d keys: %s", tried, legacyPairCode(mac.id.ID, fakeLaptopID.ID))
	fakeLaptop := tn.addWith("linux-laptop", fakeLaptopID)   // what the Mac talks to
	fakeMac := tn.addWith("Morgan's MacBook Pro", fakeMacID) // what the laptop sees

	// The Mac's user sends to "linux-laptop" (the attacker answers for it): the fake
	// laptop asks its "user", so the Mac shows a code (one accepted at once would show
	// none at all).
	src := writeTestFile(t, filepath.Join(mac.root, "src", "report.csv"), []byte("a,b\n1,2\n"), 0o644, time.Time{})
	out, err := mac.m.SendPaths(fakeLaptop.id.ID, []string{src})
	if err != nil {
		t.Fatal(err)
	}
	fakeLaptop.waitState(t, out, StatePending)
	macShows := mac.waitCode(t, out).VerifyCode
	// The attacker relays to the laptop as the Mac.
	forged := writeTestFile(t, filepath.Join(fakeMac.root, "relay", "report.csv"), []byte("a,b\n1,2\n3,4\n"), 0o644, time.Time{})
	in, err := fakeMac.m.SendPaths(laptop.id.ID, []string{forged})
	if err != nil {
		t.Fatal(err)
	}
	s := laptop.waitState(t, in, StatePending)
	if s.Peer.Name != mac.name || s.VerifyCode == "" || s.VerifyCode == macShows {
		t.Errorf("the relayed prompt %q shows %q, the Mac %q: both screens agree while an attacker relays", s.Peer.Name, s.VerifyCode, macShows)
	}
	for _, d := range []struct {
		n  *node
		id string
	}{{laptop, in}, {fakeLaptop, out}} {
		if err := d.n.m.Decline(d.id); err != nil {
			t.Error(err)
		}
	}
}
