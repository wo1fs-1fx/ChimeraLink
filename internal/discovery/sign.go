package discovery

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"chimeralink/internal/protocol"
)

// Signed datagrams (docs/SPEC.md §2.2, protocol.Announcement): every datagram
// carries ts, addrs, key and sig (and, in a reply, to), and the signature covers
// signedBytes(type, query, ts, to, addrs, device) where device is the "device"
// JSON value exactly as transmitted.

// signaturePrefix starts the bytes every discovery signature covers.
const signaturePrefix = "chimeralink-announce-v2\n"

// wireAnnouncement is protocol.Announcement with the device value kept as raw
// JSON: the signature covers those bytes exactly as transmitted, so they must not
// be re-encoded between signing and sending, or between receiving and checking.
// Field names and order match protocol.Announcement.
type wireAnnouncement struct {
	Magic  string                `json:"magic"`
	Proto  int                   `json:"proto"`
	Type   protocol.AnnounceType `json:"type"`
	Query  bool                  `json:"query,omitempty"`
	TS     int64                 `json:"ts"`
	To     string                `json:"to,omitempty"`
	Addrs  []string              `json:"addrs"`
	Key    string                `json:"key"`
	Sig    string                `json:"sig"`
	Device json.RawMessage       `json:"device"`
}

// datagram is a decoded, well-formed datagram whose key belongs to its device ID
// (decodeAnnouncement); its signature is checked separately (keyCache.verify).
type datagram struct {
	typ   protocol.AnnounceType
	query bool
	ts    int64
	to    string              // a reply's recipient (a device ID); "" otherwise
	addrs []string            // the sender's own IPv4 addresses (canonical dotted form)
	dev   protocol.DeviceInfo // sanitised
	raw   []byte              // the "device" value as received (covered by sig)
	key   []byte              // DER SubjectPublicKeyInfo; fingerprint(key) == dev.ID
	sig   []byte              // ASN.1 ECDSA signature
}

// signedBytes returns the bytes a datagram's signature covers:
// "chimeralink-announce-v2\n" + type + "\n" + "1" or "0" (query) + "\n" + decimal ts +
// "\n" + to + "\n" + the addrs joined with "," + "\n" + device.
func signedBytes(typ protocol.AnnounceType, query bool, ts int64, to string, addrs []string, device []byte) []byte {
	n := len(signaturePrefix) + len(typ) + 26 + len(to) + 1 + len(device)
	for _, a := range addrs {
		n += len(a) + 1
	}
	b := make([]byte, 0, n)
	b = append(b, signaturePrefix...)
	b = append(b, typ...)
	b = append(b, '\n')
	if query {
		b = append(b, '1')
	} else {
		b = append(b, '0')
	}
	b = append(b, '\n')
	b = strconv.AppendInt(b, ts, 10)
	b = append(b, '\n')
	b = append(b, to...)
	b = append(b, '\n')
	for i, a := range addrs {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, a...)
	}
	b = append(b, '\n')
	return append(b, device...)
}

// fingerprint returns the device ID of a DER SubjectPublicKeyInfo: its SHA-256 in
// lowercase hex (the same value as identity.FingerprintCert of a certificate with
// that key).
func fingerprint(spki []byte) string {
	sum := sha256.Sum256(spki)
	return hex.EncodeToString(sum[:])
}

// lastTS is the newest datagram timestamp this process has used. Timestamps are
// strictly increasing per process (across services and clock steps), so receivers
// can order every datagram of a device and recognise replays.
var lastTS atomic.Int64

// nextTS returns max(now in unix milliseconds, previous timestamp + 1).
func nextTS(now time.Time) int64 {
	for {
		prev := lastTS.Load()
		ts := max(now.UnixMilli(), prev+1)
		if lastTS.CompareAndSwap(prev, ts) {
			return ts
		}
	}
}

// signingKey is the public half of Options.Signer as announced.
type signingKey struct {
	id  string // device ID of the key (fingerprint of its SubjectPublicKeyInfo)
	b64 string // the "key" field: base64 of the SubjectPublicKeyInfo DER
	err error  // why Options.Signer cannot sign announcements (nil when it can)
}

// newSigningKey checks that signer is an ECDSA P-256 key, the only kind receivers
// accept, and encodes its public key.
func newSigningKey(signer crypto.Signer) signingKey {
	if signer == nil {
		return signingKey{err: errors.New("discovery: Options.Signer (this device's identity key) is required to sign announcements")}
	}
	pub, ok := signer.Public().(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return signingKey{err: fmt.Errorf("discovery: the identity key must be an ECDSA P-256 key (got %T)", signer.Public())}
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return signingKey{err: fmt.Errorf("discovery: cannot encode the identity key: %w", err)}
	}
	return signingKey{id: fingerprint(der), b64: base64.StdEncoding.EncodeToString(der)}
}

// marshalAnnouncement builds one signed datagram carrying dev (already sanitised):
// the device info is marshalled once, signed together with the type, the query
// flag, a fresh timestamp, the recipient (to: replies only) and this device's
// addresses, and embedded byte for byte.
func (s *Service) marshalAnnouncement(typ protocol.AnnounceType, query bool, to string, addrs []string, dev protocol.DeviceInfo) ([]byte, error) {
	if s.signKey.err != nil {
		return nil, s.signKey.err
	}
	if dev.ID != s.signKey.id {
		return nil, errors.New("the device ID does not belong to the identity key")
	}
	if len(addrs) == 0 || len(addrs) > maxOwnAddrs {
		return nil, fmt.Errorf("%d addresses (must be 1 to %d)", len(addrs), maxOwnAddrs)
	}
	devJSON, err := json.Marshal(dev)
	if err != nil {
		return nil, err
	}
	ts := nextTS(time.Now())
	digest := sha256.Sum256(signedBytes(typ, query, ts, to, addrs, devJSON))
	sig, err := s.opts.Signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("cannot sign the announcement: %w", err)
	}
	b, err := json.Marshal(wireAnnouncement{
		Magic:  protocol.AnnounceMagic,
		Proto:  protocol.Version,
		Type:   typ,
		Query:  query,
		TS:     ts,
		To:     to,
		Addrs:  addrs,
		Key:    s.signKey.b64,
		Sig:    base64.StdEncoding.EncodeToString(sig),
		Device: devJSON, // compact and escaped already: embedded unchanged
	})
	if err != nil {
		return nil, err
	}
	if len(b) > protocol.MaxAnnounceBytes {
		return nil, fmt.Errorf("announcement is %d bytes (limit %d)", len(b), protocol.MaxAnnounceBytes)
	}
	return b, nil
}

// verify reports whether d's signature is valid for its key (whose fingerprint
// decodeAnnouncement already matched with the device ID).
func (c *keyCache) verify(d *datagram) bool {
	pub := c.get(d.key)
	if pub == nil {
		return false
	}
	digest := sha256.Sum256(signedBytes(d.typ, d.query, d.ts, d.to, d.addrs, d.raw))
	return ecdsa.VerifyASN1(pub, digest[:], d.sig)
}

// keyCache remembers parsed public keys by their DER bytes, so the datagrams of
// known devices are verified without parsing their key again. It is bounded
// (maxKeyCache entries; a random entry makes room for a new one) and also
// remembers keys that are not ECDSA P-256 (as nil).
type keyCache struct {
	mu   sync.Mutex
	keys map[string]*ecdsa.PublicKey
}

// get returns the ECDSA P-256 public key encoded by der, or nil if der is not one.
func (c *keyCache) get(der []byte) *ecdsa.PublicKey {
	c.mu.Lock()
	pub, ok := c.keys[string(der)]
	c.mu.Unlock()
	if ok {
		return pub
	}
	pub = parseP256(der)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keys == nil {
		c.keys = make(map[string]*ecdsa.PublicKey)
	}
	if len(c.keys) >= maxKeyCache {
		for k := range c.keys { // map order is random: evict an arbitrary entry
			delete(c.keys, k)
			break
		}
	}
	c.keys[string(der)] = pub
	return pub
}

// len returns the number of cached keys (tests).
func (c *keyCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.keys)
}

// parseP256 parses a DER SubjectPublicKeyInfo and returns it if it is an ECDSA
// P-256 key (nil otherwise).
func parseP256(der []byte) *ecdsa.PublicKey {
	k, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil
	}
	pub, ok := k.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil
	}
	return pub
}
