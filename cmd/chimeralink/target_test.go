package main

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"chimeralink/internal/app"
	"chimeralink/internal/config"
	"chimeralink/internal/protocol"
	"chimeralink/internal/transfer"
)

// The user's own Mac (trusted) and a device on the network that copies its name.
const (
	idMac      = "1111aaaa00000000000000000000000000000000000000000000000000000000"
	idImpostor = "7c1022ab00000000000000000000000000000000000000000000000000000000"
)

var trustedMac = []config.TrustedDevice{{ID: idMac, Name: "MacBook Pro"}}

func macPeer(name string) app.PeerView {
	return app.PeerView{ID: idMac, ShortID: "1111-AAAA", Name: name, Trusted: true}
}

func impostorPeer() app.PeerView {
	return app.PeerView{ID: idImpostor, ShortID: "7C10-22AB", Name: "MacBook Pro"}
}

// shortTargetWait makes "send --to" give up quickly on devices that aren't online.
func shortTargetWait(t *testing.T) {
	old := targetWait
	targetWait = 300 * time.Millisecond
	t.Cleanup(func() { targetWait = old })
}

// TestResolveSendTarget: the name of a trusted device only ever matches that device,
// whatever else announces the name; other names resolve as before, with a
// warning when an untrusted device was picked by its name.
func TestResolveSendTarget(t *testing.T) {
	const (
		offline     = `Your trusted device "MacBook Pro" (1111-AAAA) isn't online.`
		anotherOne  = ` Another device called "MacBook Pro" is online (7C10-22AB), but it isn't the trusted one. To send to it anyway, use --to 7C10-22AB.`
		someoneElse = "no device named"
	)
	withPeers := func(extra ...app.PeerView) []app.PeerView { return append(peers(), extra...) }
	for _, tc := range []struct {
		name    string
		peers   []app.PeerView
		trusted []config.TrustedDevice
		target  string
		want    string // device ID, or "" for an error
		warn    bool
		err     string // the whole message for a *trustedOfflineError, else a part of it
	}{
		{"trusted and online", withPeers(macPeer("MacBook Pro"), impostorPeer()), trustedMac, "MacBook Pro", idMac, false, ""},
		{"any case and spacing", withPeers(impostorPeer(), macPeer("MacBook Pro")), trustedMac, "  macbook   PRO ", idMac, false, ""},
		{"renamed since it was trusted", withPeers(macPeer("Morgan's MBP"), impostorPeer()), trustedMac, "MacBook Pro", idMac, false, ""},
		{"only the impostor is online", withPeers(impostorPeer()), trustedMac, "MacBook Pro", "", false, offline + anotherOne},
		{"nothing is online", peers(), trustedMac, "macbook pro", "", false, offline},
		{"the impostor by its ID", withPeers(impostorPeer()), trustedMac, "7C10-22AB", idImpostor, false, ""},
		{"an untrusted device by its name", peers(), trustedMac, "Gaming PC", idGaming, true, ""},
		{"an untrusted device by a name prefix", peers(), trustedMac, "gaming", idGaming, true, ""},
		{"an untrusted device by its ID", peers(), trustedMac, "4f2a9c", idGaming, false, ""},
		{"no trusted devices: as before", withPeers(impostorPeer()), nil, "MacBook Pro", idImpostor, true, ""},
		{"trusted by its current name", withPeers(macPeer("Studio")), trustedMac, "Studio", idMac, false, ""},
		{"trusted, only in the settings", []app.PeerView{{ID: idNAS, ShortID: "ABCD-1234", Name: "NAS"}}, []config.TrustedDevice{{ID: idNAS, Name: "Old NAS"}}, "NAS", idNAS, false, ""},
		{"a trusted name prefix is no trusted name", withPeers(impostorPeer()), trustedMac, "MacBook", idImpostor, true, ""},
		{"unknown", peers(), trustedMac, "Printer", "", false, someoneElse},
	} {
		p, warn, err := resolveSendTarget(tc.peers, tc.trusted, tc.target)
		switch {
		case tc.want == "":
			if err == nil {
				t.Errorf("%s: got %s, want an error", tc.name, p.ID)
			} else if _, ok := errors.AsType[*trustedOfflineError](err); ok && err.Error() != tc.err {
				t.Errorf("%s: error\n%s\nwant\n%s", tc.name, err, tc.err)
			} else if !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %q, want %q", tc.name, err, tc.err)
			}
		case err != nil || p.ID != tc.want || warn != tc.warn:
			t.Errorf("%s: got %s warn=%v err=%v, want %s warn=%v", tc.name, p.ID, warn, err, tc.want, tc.warn)
		}
	}

	// Two trusted devices called the same.
	mac2 := config.TrustedDevice{ID: strings.Repeat("2", 64), Name: "macbook pro"}
	two := append(slices.Clone(trustedMac), mac2)
	if _, _, err := resolveSendTarget(peers(), two, "MacBook Pro"); err == nil ||
		err.Error() != `Your trusted devices called "MacBook Pro" (1111-AAAA, 2222-2222) aren't online.` {
		t.Errorf("both offline: %v", err)
	}
	if p, _, err := resolveSendTarget(withPeers(app.PeerView{ID: mac2.ID, ShortID: "2222-2222", Name: "Mac 2", Trusted: true}), two, "MacBook Pro"); err != nil || p.ID != mac2.ID {
		t.Errorf("one online: %s %v", p.ID, err)
	}
	both := withPeers(macPeer("MacBook Pro"), app.PeerView{ID: mac2.ID, ShortID: "2222-2222", Name: "MacBook Pro", Trusted: true})
	if _, _, err := resolveSendTarget(both, two, "MacBook Pro"); !errors.Is(err, errAmbiguous) || !strings.Contains(err.Error(), "2222-2222") {
		t.Errorf("both online: %v", err)
	}
	// Several impostors.
	imp2 := app.PeerView{ID: strings.Repeat("3", 64), ShortID: "3333-3333", Name: "MACBOOK PRO"}
	_, _, err := resolveSendTarget(withPeers(impostorPeer(), imp2), trustedMac, "MacBook Pro")
	if err == nil || !strings.HasPrefix(err.Error(), offline+` Other devices called "MacBook Pro" are online (7C10-22AB, 3333-3333)`) {
		t.Errorf("two impostors: %v", err)
	}
	// "chimeralink trust/untrust" reserve the name in the same way; without trusted
	// devices names match as before.
	if _, err := resolveTarget(withPeers(impostorPeer()), trustedMac, "MacBook Pro"); err == nil || !strings.HasPrefix(err.Error(), offline+` Another device called "MacBook Pro" is online (7C10-22AB)`) {
		t.Errorf("trust with the trusted Mac away: %v", err)
	}
	if p, err := resolveTarget(withPeers(impostorPeer()), nil, "MacBook Pro"); err != nil || p.ID != idImpostor {
		t.Errorf("resolveTarget = %s %v", p.ID, err)
	}
}

// TestSendToTrustedDeviceName: "chimeralink send --to NAME" never sends to a device that
// merely copies the name of a trusted one (the trusted device is asleep, or a forged
// "bye" removed it), and notes when it sends to an untrusted device chosen by name.
func TestSendToTrustedDeviceName(t *testing.T) {
	shortTargetWait(t)
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	id := strings.Repeat("ef", 16)
	frame := func(name string) string {
		done, _ := json.Marshal(transfer.Snapshot{ID: id, Direction: transfer.Outgoing, State: transfer.StateDone, Peer: transfer.PeerRef{Name: name},
			Items: []protocol.ItemSummary{{Name: "run-42.tar.gz", Files: 1}}})
		return "event: transfer\ndata: " + string(done) + "\n\n"
	}
	fi.mu.Lock()
	fi.state.Settings.TrustedDevices = trustedMac
	fi.state.Peers = append(peers(), impostorPeer())
	fi.after = []string{frame("MacBook Pro")} // a send, which must not happen, ends at once
	fi.mu.Unlock()
	file := writeTemp(t, "run-42.tar.gz", "results")

	code, out, errOut := runCLI(t, "--config-dir", dir, "send", "--to", "MacBook Pro", file)
	want := `chimeralink: Your trusted device "MacBook Pro" (1111-AAAA) isn't online. Another device called "MacBook Pro" is online (7C10-22AB), but it isn't the trusted one. To send to it anyway, use --to 7C10-22AB.` + "\n"
	if code != exitFail || errOut != want || out != "" {
		t.Fatalf("send to the impostor = %d, stdout %q, stderr\n%s\nwant\n%s", code, out, errOut, want)
	}
	if _, _, sent, _, _ := fi.recorded(); len(sent) != 0 {
		t.Fatalf("sent %+v", sent)
	}

	// By its ID the other device can still be chosen, without a note.
	if code, _, errOut := runCLI(t, "--config-dir", dir, "send", "--to", "7C10-22AB", file); code != exitOK || strings.Contains(errOut, "Note:") {
		t.Fatalf("send by ID = %d %q", code, errOut)
	}
	// An untrusted device chosen by its name: sent, with a note on stderr.
	fi.mu.Lock()
	fi.after = []string{frame("Gaming PC")}
	fi.mu.Unlock()
	code, out, errOut = runCLI(t, "--config-dir", dir, "send", "--to", "gaming pc", file)
	// The note promises no code: a device that accepts at once (it trusts this one) shows none.
	if note := `Note: "Gaming PC" (4F2A-9C1B) isn't a trusted device yet. If it asks to accept, check that both screens show the same verification code.` + "\n"; code != exitOK || errOut != note || out != "Sent run-42.tar.gz to Gaming PC.\n" {
		t.Fatalf("send by an untrusted name = %d, stdout %q, stderr %q", code, out, errOut)
	}
	// The trusted device is back: its name means it, and there is nothing to note.
	fi.mu.Lock()
	fi.state.Peers = append(peers(), impostorPeer(), macPeer("MacBook Pro"))
	fi.after = []string{frame("MacBook Pro")}
	fi.mu.Unlock()
	if code, _, errOut := runCLI(t, "--config-dir", dir, "send", "--to", "macbook pro", file); code != exitOK || errOut != "" {
		t.Fatalf("send to the trusted device = %d %q", code, errOut)
	}
	_, _, sent, _, _ := fi.recorded()
	var to []string
	for _, s := range sent {
		to = append(to, s.PeerID)
	}
	if !slices.Equal(to, []string{idImpostor, idGaming, idMac}) {
		t.Fatalf("sent to %v", to)
	}
}

// TestIDPrefix: what reads as the beginning of a device ID.
func TestIDPrefix(t *testing.T) {
	for in, want := range map[string]string{
		"4F2A-9C1B":            "4f2a9c1b",
		" 4f2a9c ":             "4f2a9c",
		"77aa":                 "77aa",
		"1111-":                "1111",
		idMac:                  idMac,
		"1111-" + idMac[4:]:    idMac,
		strings.ToUpper(idMac): idMac,
		"4f2":                  "",
		"4f2-a9c1":             "",
		"4f2a--9c":             "",
		"4f2a-9c-1b":           "",
		"Gaming":               "",
		"nas.local":            "",
		idMac + "0":            "",
		"":                     "",
	} {
		if got, ok := idPrefix(in); got != want || ok != (want != "") {
			t.Errorf("idPrefix(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
}

// TestIDLikeNameNeverTakesAnIDTarget: a device that calls itself after the trusted
// Mac's short ID or full ID gets neither "send --to <ID>" nor "trust <ID>" nor
// "untrust <ID>", whether the Mac is online or not: a target that looks like an ID
// is an ID first, and a trusted device's ID is reserved for it.
func TestIDLikeNameNeverTakesAnIDTarget(t *testing.T) {
	mac := macPeer("MacBook Pro")
	for _, target := range []string{"1111-AAAA", "1111aaaa", idMac, strings.ToUpper(idMac)} {
		evil := app.PeerView{ID: idImpostor, ShortID: "7C10-22AB", Name: target}
		p, warn, err := resolveSendTarget([]app.PeerView{mac, evil}, trustedMac, target)
		if err != nil || p.ID != idMac {
			t.Errorf("send --to %q with the trusted Mac online: got %s (warn=%v, err=%v), want the Mac", target, p.ShortID, warn, err)
		}
		// chimeralink trust resolves the same way, with or without trusted devices.
		for _, trusted := range [][]config.TrustedDevice{trustedMac, nil} {
			if p, err := resolveTarget([]app.PeerView{mac, evil}, trusted, target); err != nil || p.ID != idMac {
				t.Errorf("trust %q (%d trusted): got %s (err=%v), want the Mac", target, len(trusted), p.ShortID, err)
			}
		}

		// The Mac is away: nothing stands in for it.
		another := ` Another device called "` + target + `" is online (7C10-22AB), but it isn't the trusted one.`
		_, _, err = resolveSendTarget([]app.PeerView{evil}, trustedMac, target)
		if want := `Your trusted device "MacBook Pro" (1111-AAAA) isn't online.` + another + ` To send to it anyway, use --to 7C10-22AB.`; err == nil || err.Error() != want {
			t.Errorf("send --to %q with the Mac away: %v\nwant %s", target, err, want)
		}
		_, err = resolveTarget([]app.PeerView{evil}, trustedMac, target)
		te, ok := errors.AsType[*trustedOfflineError](err)
		if !ok {
			t.Fatalf("trust %q with the Mac away: %v", target, err)
		}
		te.trust = true
		if want := `Your trusted device "MacBook Pro" (1111-AAAA) isn't online.` + another + ` To trust it anyway, run: chimeralink trust 7C10-22AB`; te.Error() != want {
			t.Errorf("trust %q with the Mac away: %s\nwant %s", target, te.Error(), want)
		}
		// chimeralink untrust also knows the devices that are away.
		if p, err := resolveTarget(withTrustedDevices([]app.PeerView{evil}, trustedMac), trustedMac, target); err != nil || p.ID != idMac {
			t.Errorf("untrust %q with the Mac away: got %s (err=%v), want the Mac", target, p.ShortID, err)
		}
	}
}

// TestTrustedIDPrefixIsReserved: a target that begins a trusted device's ID only
// ever means that device, also when another device made its own ID begin the same way
// (4 characters take no time to find, a short ID hours of computing).
func TestTrustedIDPrefixIsReserved(t *testing.T) {
	grinder := app.PeerView{ID: "1111aaaa77" + strings.Repeat("0", 54), ShortID: "1111-AAAA", Name: "Studio"}
	other := app.PeerView{ID: "1111bbbb" + strings.Repeat("0", 56), ShortID: "1111-BBBB", Name: "Laptop"}
	mac := macPeer("MacBook Pro")
	for _, target := range []string{"1111", "1111-a", "1111-AAAA", "1111aaaa0"} {
		if p, warn, err := resolveSendTarget([]app.PeerView{grinder, other, mac}, trustedMac, target); err != nil || p.ID != idMac || warn {
			t.Errorf("send --to %q with the Mac online: got %s warn=%v err=%v", target, p.ShortID, warn, err)
		}
	}

	// The Mac is away: the lookalike's short ID is the Mac's too, so its full ID is
	// what picks it (without a note: it was chosen by its ID).
	_, _, err := resolveSendTarget([]app.PeerView{grinder}, trustedMac, "1111-AAAA")
	want := `Your trusted device "MacBook Pro" (1111-AAAA) isn't online. Another device called "Studio" is online (1111-AAAA), but it isn't the trusted one. To send to it anyway, use --to ` + grinder.ID + `.`
	if err == nil || err.Error() != want {
		t.Errorf("Mac away: %v\nwant %s", err, want)
	}
	if p, warn, err := resolveSendTarget([]app.PeerView{grinder}, trustedMac, grinder.ID); err != nil || p.ID != grinder.ID || warn {
		t.Errorf("by its full ID: got %s warn=%v err=%v", p.ShortID, warn, err)
	}
	_, _, err = resolveSendTarget([]app.PeerView{grinder, other}, trustedMac, "1111")
	want = `Your trusted device "MacBook Pro" (1111-AAAA) isn't online. Other devices that match are online ("Studio" (` + grinder.ID + `), "Laptop" (1111-BBBB)), but none of them is the trusted one. To send to one of them anyway, use --to with its ID.`
	if err == nil || err.Error() != want {
		t.Errorf("Mac away, two lookalikes: %v\nwant %s", err, want)
	}
	// Two trusted devices begin the same way and both are away.
	two := append(slices.Clone(trustedMac), config.TrustedDevice{ID: other.ID, Name: "iMac"})
	_, _, err = resolveSendTarget([]app.PeerView{grinder}, two, "1111")
	if want := `Your trusted devices "MacBook Pro" (1111-AAAA), "iMac" (1111-BBBB) aren't online. Another device called "Studio" is online (1111-AAAA), but it isn't the trusted one. To send to it anyway, use --to ` + grinder.ID + `.`; err == nil || err.Error() != want {
		t.Errorf("two trusted away: %v\nwant %s", err, want)
	}
	// Untrusted devices whose short IDs are the same are told apart by their full IDs.
	twin := app.PeerView{ID: "1111aaaa88" + strings.Repeat("0", 54), ShortID: "1111-AAAA", Name: "Twin"}
	_, _, err = resolveSendTarget([]app.PeerView{grinder, twin}, nil, "1111-AAAA")
	if !errors.Is(err, errAmbiguous) || !strings.Contains(err.Error(), "Studio ("+grinder.ID+")") || !strings.Contains(err.Error(), "Twin ("+twin.ID+")") {
		t.Errorf("same short IDs: %v", err)
	}
}

// TestIDTargetsBeforeNames: among devices that aren't trusted too, a target that
// looks like an ID means the devices whose ID begins with it; a name only counts when
// no device's ID does, and a trusted device's name always does.
func TestIDTargetsBeforeNames(t *testing.T) {
	copycat := app.PeerView{ID: idImpostor, ShortID: "7C10-22AB", Name: "4F2A-9C1B"}
	cafe := app.PeerView{ID: strings.Repeat("e", 64), ShortID: "EEEE-EEEE", Name: "Cafe"}
	all := append(peers(), copycat, cafe)
	for _, tc := range []struct {
		target, want string
		warn         bool
	}{
		{"4F2A-9C1B", idGaming, false}, // Gaming PC's short ID, not the device called that
		{"4f2a9c1b", idGaming, false},
		{"7c10", idImpostor, false},
		{"Cafe", cafe.ID, true}, // a name of hex digits that begins no ID
	} {
		if p, warn, err := resolveSendTarget(all, nil, tc.target); err != nil || p.ID != tc.want || warn != tc.warn {
			t.Errorf("send --to %q: got %s warn=%v err=%v, want %s warn=%v", tc.target, p.ShortID, warn, err, tc.want, tc.warn)
		}
	}
	kitchen := app.PeerView{ID: "cafe" + strings.Repeat("1", 60), ShortID: "CAFE-1111", Name: "Kitchen"}
	if p, _, err := resolveSendTarget(append(all, kitchen), nil, "Cafe"); err != nil || p.ID != kitchen.ID {
		t.Errorf("an ID beginning like the name: got %s err=%v, want Kitchen", p.ShortID, err)
	}
	trustedCafe := []config.TrustedDevice{{ID: cafe.ID, Name: "Cafe"}}
	if p, warn, err := resolveSendTarget(append(all, kitchen), trustedCafe, "Cafe"); err != nil || p.ID != cafe.ID || warn {
		t.Errorf("the trusted Cafe: got %s warn=%v err=%v", p.ShortID, warn, err)
	}
}

// TestRenamedTrustedDeviceNameReserved: the name a trusted device uses now is
// reserved for it like the one it was trusted under. While the renamed Mac is away
// its new name is reserved through the settings, which the core updates when a
// trusted device renames itself; while it is online, the name it announces is
// reserved even before the settings caught up, so a lookalike neither gets the send
// nor makes it ambiguous.
func TestRenamedTrustedDeviceNameReserved(t *testing.T) {
	const newName = "Morgan's MacBook Pro"
	evil := app.PeerView{ID: idImpostor, ShortID: "7C10-22AB", Name: newName}
	renamed := []config.TrustedDevice{{ID: idMac, Name: newName}}
	if p, warn, err := resolveSendTarget([]app.PeerView{evil}, renamed, newName); err == nil || p.ID == idImpostor {
		t.Errorf("Mac (now %q) asleep: send went to %s (warn=%v)", newName, p.ShortID, warn)
	} else if _, ok := errors.AsType[*trustedOfflineError](err); !ok {
		t.Errorf("Mac asleep: %v", err)
	}
	online := []app.PeerView{evil, macPeer(newName)}
	for _, target := range []string{newName, "morgan's  macbook pro", "MacBook Pro"} {
		if p, warn, err := resolveSendTarget(online, trustedMac, target); err != nil || p.ID != idMac || warn {
			t.Errorf("send --to %q, Mac online as %q: got %s warn=%v err=%v", target, newName, p.ShortID, warn, err)
		}
		if p, err := resolveTarget(online, trustedMac, target); err != nil || p.ID != idMac {
			t.Errorf("trust %q, Mac online as %q: got %s err=%v", target, newName, p.ShortID, err)
		}
	}
}

// TestTrustAndUntrustByID: "chimeralink trust" names the device it trusted and the
// fingerprint that device shows under Settings → About; IDs and trusted devices' names
// pick only the device they belong to, for trust, untrust and send --to alike.
func TestTrustAndUntrustByID(t *testing.T) {
	shortTargetWait(t)
	dir := t.TempDir()
	fi := startFakeInstance(t, dir)
	selfID := strings.Repeat("5", 64)
	mac := app.PeerView{ID: idMac, ShortID: "1111-AAAA", Name: "MacBook Pro", Fingerprint: "1111 AAAA 0000 0000 0000"}
	evil := app.PeerView{ID: idImpostor, ShortID: "7C10-22AB", Name: "1111-AAAA"}
	fi.mu.Lock()
	fi.state.Self.ID = selfID
	fi.state.Peers = append(peers(), evil, mac)
	fi.mu.Unlock()

	code, out, errOut := runCLI(t, "--config-dir", dir, "trust", "1111-AAAA")
	if want := "Trusted \"MacBook Pro\" (1111-AAAA). Check that MacBook Pro shows the fingerprint 1111 AAAA 0000 0000 0000 under Settings → About.\n"; code != exitOK || out != want || errOut != "" {
		t.Fatalf("trust 1111-AAAA = %d, stdout %q, stderr %q, want %q", code, out, errOut, want)
	}
	// The fingerprint (80 bits) comes from the device ID, whatever the core sends.
	code, out, _ = runCLI(t, "--config-dir", dir, "trust", "nas")
	if want := "Trusted \"NAS\" (ABCD-1234). Check that NAS shows the fingerprint ABCD 1234 0000 0000 0000 under Settings → About.\n"; code != exitOK || out != want {
		t.Fatalf("trust nas = %d %q, want %q", code, out, want)
	}

	// The Mac is trusted now, and away.
	mac.Trusted = true
	fi.mu.Lock()
	fi.state.Settings.TrustedDevices = trustedMac
	fi.state.Peers = append(peers(), evil)
	fi.after = []string{"event: transfer\ndata: {}\n\n"}
	fi.mu.Unlock()
	code, out, errOut = runCLI(t, "--config-dir", dir, "trust", "1111-AAAA")
	if want := "chimeralink: Your trusted device \"MacBook Pro\" (1111-AAAA) isn't online. Another device called \"1111-AAAA\" is online (7C10-22AB), but it isn't the trusted one. To trust it anyway, run: chimeralink trust 7C10-22AB\n"; code != exitFail || errOut != want || out != "" {
		t.Fatalf("trust while the Mac is away = %d, stdout %q, stderr\n%s\nwant\n%s", code, out, errOut, want)
	}
	code, out, errOut = runCLI(t, "--config-dir", dir, "send", "--to", "1111-AAAA", "--text", "secret")
	if code != exitFail || !strings.HasPrefix(errOut, "chimeralink: Your trusted device \"MacBook Pro\" (1111-AAAA) isn't online.") || !strings.Contains(errOut, "use --to 7C10-22AB.") {
		t.Fatalf("send while the Mac is away = %d, stdout %q, stderr %q", code, out, errOut)
	}
	code, out, errOut = runCLI(t, "--config-dir", dir, "untrust", "1111-AAAA")
	if code != exitOK || out != "MacBook Pro is no longer trusted.\n" {
		t.Fatalf("untrust = %d, stdout %q, stderr %q", code, out, errOut)
	}
	_, _, sent, _, trusted := fi.recorded()
	if len(sent) != 0 || !maps.Equal(trusted, map[string]bool{idMac: false, idNAS: true}) {
		t.Fatalf("sent %+v, trust changes %v", sent, trusted)
	}

	// Back online: the ID means the Mac, with no note.
	fi.mu.Lock()
	fi.state.Peers = append(peers(), evil, mac)
	done, _ := json.Marshal(transfer.Snapshot{ID: strings.Repeat("ef", 16), Direction: transfer.Outgoing, State: transfer.StateDone, Peer: transfer.PeerRef{Name: "MacBook Pro"}, Kind: protocol.KindText})
	fi.after = []string{"event: transfer\ndata: " + string(done) + "\n\n"}
	fi.mu.Unlock()
	if code, out, errOut := runCLI(t, "--config-dir", dir, "send", "--to", "1111-AAAA", "--text", "secret"); code != exitOK || errOut != "" || !strings.Contains(out, "to MacBook Pro") {
		t.Fatalf("send to the Mac = %d, stdout %q, stderr %q", code, out, errOut)
	}
	if _, _, sent, _, _ := fi.recorded(); len(sent) != 1 || sent[0].PeerID != idMac {
		t.Fatalf("sent %+v", sent)
	}
}
