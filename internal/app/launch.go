package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Window launch codes (docs/SPEC.md §4). A window that another program opens — the
// desktop companion, the CLI launcher, a browser started by this core, the
// xdg-open/Firefox fallback — gets its address on that program's command line, which
// every local user can read (/proc/<pid>/cmdline). So that address never carries the
// long-lived UI token: it carries a single-use code that expires after a minute, and
// the page trades it for the token with POST /api/local/redeem.
const (
	launchCodeBytes = 16               // random bytes per code: 22 base64url characters
	launchCodeLen   = 22               // base64.RawURLEncoding.EncodedLen(launchCodeBytes)
	launchCodeTTL   = 60 * time.Second // how long a code can be redeemed
	maxLaunchCodes  = 16               // outstanding codes; beyond this the oldest is dropped
	maxRedeemBody   = 4 << 10          // POST /api/local/redeem needs no token: keep it small
	launchFragment  = "/#code="        // follows the UI's base address in a launch URL

	// launchExpiredMessage answers an unknown, used or expired code.
	launchExpiredMessage = "This link has expired. Open ChimeraLink again."
	// foreignUserMessage answers a connection that another local user opened.
	foreignUserMessage = "This ChimeraLink belongs to another user of this computer."
	// notLoopbackMessage answers a connection from an address that isn't a loopback
	// address (a local program that bound its socket to a network address).
	notLoopbackMessage = "This ChimeraLink only answers connections from this computer's own loopback address."
	// unknownPeerMessage answers every request on a connection whose owner couldn't be
	// checked on a system where that normally works (Linux).
	unknownPeerMessage = "This ChimeraLink couldn't check who is connecting."
)

// launchCodes holds the outstanding launch codes of this core. They live in memory
// only: after a restart the page asks the user to open ChimeraLink again.
type launchCodes struct {
	mu    sync.Mutex
	codes []launchCode     // oldest first
	now   func() time.Time // the clock (tests replace it)
}

type launchCode struct {
	code    string
	expires time.Time
}

func (l *launchCodes) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// issue creates a new code, valid for launchCodeTTL.
func (l *launchCodes) issue() string {
	b := make([]byte, launchCodeBytes)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (it panics on catastrophic errors)
	code := base64.RawURLEncoding.EncodeToString(b)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock()
	l.codes = slices.DeleteFunc(l.codes, func(c launchCode) bool { return !now.Before(c.expires) })
	l.codes = append(l.codes, launchCode{code: code, expires: now.Add(launchCodeTTL)})
	if extra := len(l.codes) - maxLaunchCodes; extra > 0 {
		l.codes = slices.Delete(l.codes, 0, extra) // the oldest are dropped
	}
	return code
}

// redeem consumes code: it reports whether code was outstanding and has not expired.
// A matching code is removed either way (single use). Every outstanding code is
// compared in constant time.
func (l *launchCodes) redeem(code string) bool {
	if !validLaunchCode(code) {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	match := -1
	for i, c := range l.codes {
		if subtle.ConstantTimeCompare([]byte(c.code), []byte(code)) == 1 {
			match = i
		}
	}
	if match < 0 {
		return false
	}
	expires := l.codes[match].expires
	l.codes = slices.Delete(l.codes, match, match+1)
	return l.clock().Before(expires)
}

// validLaunchCode reports whether s looks like a launch code (22 base64url characters).
func validLaunchCode(s string) bool {
	if len(s) != launchCodeLen {
		return false
	}
	for i := range len(s) {
		switch c := s[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// launchURL returns a single-use window address of this core, for windows that this
// process opens itself (browser mode).
func (a *App) launchURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d%s%s", a.uiPort, launchFragment, a.launch.issue())
}

// launchResponse answers POST /api/local/launch.
type launchResponse struct {
	URL string `json:"url"`
}

// redeemResponse answers POST /api/local/redeem.
type redeemResponse struct {
	Token string `json:"token"`
}

// handleLaunch serves POST /api/local/launch (token required): a new launch URL for a
// window that the caller is about to open.
func (a *App) handleLaunch(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, launchResponse{URL: a.launchURL()})
}

// handleRedeem serves POST /api/local/redeem {"code"}: a window opened with a launch
// URL trades its code for the UI token. It is the one API call without the token
// (that is what it hands out); the Host, Origin and peer-user checks still apply.
// Where the owner of a connection can normally be found (Linux), peerCheck has already
// refused a connection whose owner is unknown: the code may have been read from a
// browser's command line by anyone on this computer.
func (a *App) handleRedeem(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSONLimit(w, r, &req, false, maxRedeemBody, "The request is too large."); err != nil {
		writeErr(w, err)
		return
	}
	if a.token == "" || !a.launch.redeem(strings.TrimSpace(req.Code)) {
		writeError(w, http.StatusForbidden, launchExpiredMessage)
		return
	}
	writeJSON(w, http.StatusOK, redeemResponse{Token: a.token})
}

// peerUIDWorks reports whether the owner of a local API connection can normally be
// found on this system (platform.LoopbackPeerUIDWorks).
func (a *App) peerUIDWorks() bool {
	return a.sys.loopbackPeerUIDWorks != nil && a.sys.loopbackPeerUIDWorks()
}

// ---- proving that this is the core a window talks to ----

// Proof of the UI token (docs/SPEC.md §4): a window that lost its connection checks
// that whatever answers on ChimeraLink's address knows the token before it sends the token
// there (after a restart another program may have taken the port).
const (
	proofContext   = "chimeralink-proof-v1\n" // starts the HMAC message
	minProofNonce  = 16                       // hex characters
	maxProofNonce  = 64
	badNonceReason = "Missing or invalid nonce (16 to 64 lowercase hex characters)."
)

// proofResponse answers GET /api/local/proof.
type proofResponse struct {
	Proof string `json:"proof"`
}

// handleProof serves GET /api/local/proof?nonce=<16–64 lowercase hex characters>:
// {"proof": lowercase hex HMAC-SHA256(key = the UI token, message =
// "chimeralink-proof-v1\n" + the UI port in decimal + "\n" + nonce)}. It needs no token
// (it proves the server, not the client); the Host, Origin and peer-user checks
// apply. Including the port means an answer from the core on another port can't be
// replayed by a program that took over the window's port.
func (a *App) handleProof(w http.ResponseWriter, r *http.Request) {
	nonces := r.URL.Query()["nonce"]
	if len(nonces) != 1 || !validProofNonce(nonces[0]) {
		writeError(w, http.StatusBadRequest, badNonceReason)
		return
	}
	// The token is loaded before the UI listener serves, so a valid nonce always gets
	// 200: windows treat any other answer as "something else is answering here".
	writeJSON(w, http.StatusOK, proofResponse{Proof: uiProof(a.token, a.uiPort, nonces[0])})
}

// uiProof computes the answer of GET /api/local/proof.
func uiProof(token string, port int, nonce string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(proofContext + strconv.Itoa(port) + "\n" + nonce))
	return hex.EncodeToString(mac.Sum(nil))
}

// validProofNonce reports whether s is 16 to 64 lowercase hex characters.
func validProofNonce(s string) bool {
	if len(s) < minProofNonce || len(s) > maxProofNonce {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ---- the other end of a local API connection ----

// peerUIDKey is the context key of a connection's owner lookup (a func() (uid int,
// known bool) that runs the lookup at most once).
type peerUIDKey struct{}

// connContext is the UI server's http.Server.ConnContext. http.Server calls it in its
// accept loop, so it does not look anything up itself: it stores a lookup that runs
// at most once, on the connection's own goroutine, when the first request is checked
// (peerCheck). Finding a socket's owner can take a while on a busy system (Linux reads
// the kernel's socket table), and connections must never wait for each other's
// lookups.
func (a *App) connContext(ctx context.Context, c net.Conn) context.Context {
	lookup := a.sys.loopbackPeerUID
	if lookup == nil {
		return ctx
	}
	local, remote := c.LocalAddr(), c.RemoteAddr()
	return context.WithValue(ctx, peerUIDKey{}, sync.OnceValues(func() (int, bool) {
		return lookup(local, remote)
	}))
}

// connPeerOf returns the local user that opened r's connection (docs/SPEC.md §4;
// Linux only): known is false when the owner can't be determined (other OSes, a
// socket that is gone, a lookup that failed).
func connPeerOf(r *http.Request) (uid int, known bool) {
	if lookup, ok := r.Context().Value(peerUIDKey{}).(func() (int, bool)); ok {
		return lookup()
	}
	return 0, false
}

// peerCheck answers 403 to every request — UI files and API alike — on a connection
// that doesn't come from a loopback address (on Linux a local program can connect to
// 127.0.0.1 from a socket bound to one of the computer's network addresses) or that
// another local user opened, so another account can neither use a leaked token or
// launch code nor read the UI.
//
// Where owners can normally be found (Linux, platform.LoopbackPeerUIDWorks), a
// connection whose owner is unknown is refused the same way: its client
// socket is gone by the time the request is checked, as when another account writes a
// request with a leaked token and closes its socket at once, which would otherwise
// run with the usual token rules although that account never reads the answer. Every
// real client (a browser, the command line, the desktop companion, sshd forwarding a
// port) holds its socket while it waits for the answer. Elsewhere an unknown owner
// gets the usual Host, Origin and token checks.
func (a *App) peerCheck(next http.Handler) http.Handler {
	own := os.Getuid()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackRemote(r.RemoteAddr) {
			if onceAMinute(&a.offLoopbackLogAt) {
				a.logf("local api: refused a connection from %s, which isn't a loopback address", r.RemoteAddr)
			}
			w.Header().Set("Connection", "close")
			writeError(w, http.StatusForbidden, notLoopbackMessage)
			return
		}
		uid, known := connPeerOf(r)
		switch {
		case known && uid != own:
			if onceAMinute(&a.foreignLogAt) {
				a.logf("local api: refused a connection from another user of this computer (uid %d)", uid)
			}
			w.Header().Set("Connection", "close")
			writeError(w, http.StatusForbidden, foreignUserMessage)
			return
		case !known && a.peerUIDWorks():
			if onceAMinute(&a.unknownLogAt) {
				a.logf("local api: refused a connection from %s: couldn't tell which user opened the connection", r.RemoteAddr)
			}
			w.Header().Set("Connection", "close")
			writeError(w, http.StatusForbidden, unknownPeerMessage)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackRemote reports whether a connection's remote address ("ip:port") is a
// loopback address (127.0.0.0/8, ::1 or an IPv4-mapped 127.x.y.z).
func loopbackRemote(remote string) bool {
	ap, err := netip.ParseAddrPort(remote)
	return err == nil && ap.Addr().Unmap().IsLoopback()
}

// onceAMinute reports whether something rate-limited to once a minute may happen now
// (last holds the unix nanoseconds of the previous time).
func onceAMinute(last *atomic.Int64) bool {
	now := time.Now().UnixNano()
	prev := last.Load()
	if prev != 0 && now-prev < int64(time.Minute) {
		return false
	}
	return last.CompareAndSwap(prev, now)
}

// ---- keeping secrets out of logs ----

// urlSecret matches the secret part of a launch or UI address ("#code=…", "#token=…",
// "?token=…").
var urlSecret = regexp.MustCompile(`([#?&](?:code|token)=)[A-Za-z0-9_-]+`)

// redactURLSecrets replaces launch codes and UI tokens in s (for example a window
// address that a browser or xdg-open quoted in its error) before s is logged or
// printed.
func redactURLSecrets(s string) string {
	if !strings.Contains(s, "code=") && !strings.Contains(s, "token=") {
		return s
	}
	return urlSecret.ReplaceAllString(s, "${1}…")
}
