// Package protocol defines the ChimeraLink wire format shared by every device:
// discovery datagrams, the peer HTTPS API payloads, limits and helpers.
//
// This package is complete and frozen; other packages depend on its exact JSON.
package protocol

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
)

// Version is the wire protocol version carried in announcements and DeviceInfo.
const Version = 1

// Network defaults.
const (
	DefaultPort      = 47474           // TCP peer API (HTTPS) and UDP discovery
	DefaultUIPort    = 47475           // local UI/API, bound to 127.0.0.1 only
	DefaultSharePort = 47476           // "Get ChimeraLink" download page (plain HTTP, opt-in)
	MulticastGroup   = "239.255.74.74" // discovery multicast group (IPv4)
	AnnounceMagic    = "chimeralink"
)

// Limits.
const (
	MaxAnnounceBytes   = 4096
	MaxTextBytes       = 1 << 20  // 1 MiB of UTF-8 text per text transfer
	MaxOfferBytes      = 64 << 20 // max JSON size of an Offer
	MaxFiles           = 200000   // max manifest entries per transfer
	MaxNameBytes       = 255      // max bytes per path component after sanitising
	MaxPathDepth       = 64       // max components in a manifest path
	MaxPathBytes       = 4096     // max bytes of a manifest path
	MaxDeviceNameRunes = 64
	MaxSASRevealBytes  = 1 << 10 // max size of a SASReveal body
)

// Peer API paths.
const (
	PathInfo      = "/api/v1/info"
	PathTransfers = "/api/v1/transfers"
)

// TransferPath is the status (GET) / cancel (DELETE) path of a transfer.
func TransferPath(id string) string { return PathTransfers + "/" + id }

// TransferDataPath is the upload (PUT) path of a transfer.
func TransferDataPath(id string) string { return PathTransfers + "/" + id + "/data" }

// TransferSASPath is the path (POST) where the sender reveals its verification nonce.
func TransferSASPath(id string) string { return PathTransfers + "/" + id + "/sas" }

// Platform identifies the operating system of a device.
type Platform string

const (
	PlatformMac     Platform = "macos"
	PlatformWindows Platform = "windows"
	PlatformLinux   Platform = "linux"
	PlatformOther   Platform = "other"
)

// ReceiveMode controls who may send to a device.
type ReceiveMode string

const (
	ReceiveEveryone ReceiveMode = "everyone" // prompt for unknown devices, auto-accept trusted ones
	ReceiveTrusted  ReceiveMode = "trusted"  // only trusted devices (others are declined)
	ReceiveOff      ReceiveMode = "off"      // decline everything
)

// Valid reports whether m is one of the known modes.
func (m ReceiveMode) Valid() bool {
	return m == ReceiveEveryone || m == ReceiveTrusted || m == ReceiveOff
}

// DeviceInfo describes a device. It is announced over UDP in datagrams signed with
// the device's identity key (see Announcement) and returned by GET /api/v1/info
// (authenticated by TLS).
type DeviceInfo struct {
	ID       string      `json:"id"`             // SHA-256(SPKI) hex, 64 lowercase chars
	Name     string      `json:"name"`           // user-visible device name
	Platform Platform    `json:"platform"`       // macos | windows | linux | other
	Kind     string      `json:"kind,omitempty"` // laptop | desktop | server | unknown
	Version  string      `json:"version"`        // app version string
	Protocol int         `json:"protocol"`       // wire protocol version (= Version)
	Port     int         `json:"port"`           // TCP port of the peer HTTPS API
	Receive  ReceiveMode `json:"receive"`        // current receive mode
}

// AnnounceType is the kind of discovery datagram.
type AnnounceType string

const (
	AnnounceHello AnnounceType = "announce" // periodic / startup announcement
	AnnounceReply AnnounceType = "reply"    // unicast answer to an announcement
	AnnounceBye   AnnounceType = "bye"      // device is going away
)

// Announcement is the JSON payload of a discovery UDP datagram (at most
// MaxAnnounceBytes; discovery format v2, docs/SPEC.md §2.2). Every datagram
// (announce, reply and bye) is signed with the sender's identity key, so a
// receiver can tell that it comes from the device whose ID it carries, from an
// address that device announces as its own, and, for a reply, that it was meant
// for the receiver.
//
// TS is the sender's clock in unix milliseconds, strictly increasing per sending
// process (max(now, previous + 1)); the copies of one datagram sent over several
// paths (multicast, broadcast, unicast) carry the same TS. To is set in a reply
// only: the device ID (64 lowercase hex characters) of the device whose datagram
// the reply answers; announce and bye leave it out (or empty). Addrs lists the
// sender's own IPv4 addresses in canonical dotted-decimal form ("203.0.113.23"),
// ranked so that the cap keeps the useful ones: the address of the IPv4 default
// route first, then those of interfaces with physical-looking names, the other
// interfaces' and those of bridges and virtual interfaces last, then its loopback
// addresses when it also talks over loopback; 1 to 32 entries. A sender sends a
// multicast or broadcast copy only where it leaves from a listed address. Key is
// the standard, padded base64 encoding of the DER SubjectPublicKeyInfo
// (x509.MarshalPKIXPublicKey) of the sender's ECDSA P-256 public key; its
// SHA-256 in lowercase hex is the device ID. Sig is the standard, padded base64
// encoding of the ASN.1 ECDSA signature with SHA-256 over the bytes
//
//	"chimeralink-announce-v2\n" + type + "\n" + ("1" if query else "0") + "\n" +
//	decimal TS + "\n" + to + "\n" + strings.Join(addrs, ",") + "\n" +
//	the exact bytes of the "device" JSON value as transmitted
//
// (to and addrs as decoded from the JSON, to being "" when absent; the device
// value from its opening '{' to its closing '}'; whitespace around it is not
// covered).
//
// Receivers accept a datagram only if Key parses as an ECDSA P-256 public key,
// hex(SHA-256(key DER)) equals device.id, Addrs has 1 to 32 entries, each a
// canonical dotted-decimal IPv4 address, the packet's source IP is one of them,
// a reply's To is the receiver's own device ID (announce and bye carry no To),
// and Sig verifies over the received bytes. Anything else (including a datagram
// without ts, key, sig or addrs, a datagram relayed from another address and a
// reply meant for another device) is invalid and changes nothing. The receiver
// records the sender at the packet's source IP and device.port. Per device ID a
// receiver keeps the newest accepted TS:
//
//   - an announce or reply with an older TS is ignored;
//   - one with an equal TS is the same datagram arriving over another path
//     (another of the sender's addresses): within about a second of the first
//     copy it may add its source as an address of the device in a free slot,
//     but it never replaces an address, never comes first and never changes the
//     device's info or freshness;
//   - a bye is honoured only if the device is in the receiver's table and its TS
//     is at least the newest accepted TS; the device is then removed;
//   - once a device has left the receiver's table (bye, silence, eviction), its
//     newest TS (a bye's, if it said bye) is remembered for an hour (for at most
//     4096 devices) and anything not newer is ignored: replayed older datagrams
//     cannot bring it back, and a device whose clock went backwards is seen
//     again once its clock passes that TS (or an hour after it left);
//   - a bye for a device that is not in the table is ignored and remembered
//     nowhere.
//
// Receivers also bound their device tables to 512 devices: UDP datagrams from one
// source IP may introduce at most 16 devices per minute that the receiver doesn't
// remember from the last hour (trusted devices and devices introduced over TLS are
// exempt), and
// when the table is full the least recently seen device that is neither trusted
// nor confirmed over TLS within the last 20 s makes room for a newcomer. They
// show device names that look like device IDs (after trimming,
// ^[0-9A-Fa-f]{4}-?[0-9A-Fa-f]{4,64}$) as "Device <name>" (see package
// discovery).
type Announcement struct {
	Magic  string       `json:"magic"`           // always AnnounceMagic
	Proto  int          `json:"proto"`           // always Version
	Type   AnnounceType `json:"type"`            // announce | reply | bye
	Query  bool         `json:"query,omitempty"` // ask every receiver for a unicast reply
	TS     int64        `json:"ts"`              // sender unix milliseconds, strictly increasing per process
	To     string       `json:"to,omitempty"`    // reply only: the device ID of the device it answers
	Addrs  []string     `json:"addrs"`           // the sender's own IPv4 addresses, dotted (1-32)
	Key    string       `json:"key"`             // base64 (std, padded) SPKI DER of the sender's public key
	Sig    string       `json:"sig"`             // base64 ASN.1 ECDSA-SHA256 signature (see above)
	Device DeviceInfo   `json:"device"`          // signed exactly as transmitted
}

// FileEntry is one manifest entry of a file transfer.
type FileEntry struct {
	Path    string `json:"path"`            // slash-separated relative path, e.g. "Photos/a.jpg"
	Size    int64  `json:"size"`            // bytes (0 for directories)
	ModTime int64  `json:"mtime,omitempty"` // unix milliseconds (0 = unknown)
	Dir     bool   `json:"dir,omitempty"`   // directory entry (no data)
	Exec    bool   `json:"exec,omitempty"`  // executable bit (applied on unix receivers)
}

// TransferKind distinguishes file and text transfers.
type TransferKind string

const (
	KindFiles TransferKind = "files"
	KindText  TransferKind = "text"
)

// Offer is the body of POST /api/v1/transfers.
type Offer struct {
	TransferID string       `json:"transfer_id"` // NewID() chosen by the sender
	Sender     DeviceInfo   `json:"sender"`      // sender.ID must equal the TLS client fingerprint
	Kind       TransferKind `json:"kind"`
	Files      []FileEntry  `json:"files,omitempty"`
	TotalSize  int64        `json:"total_size"`
	Text       string       `json:"text,omitempty"`
}

// Status values used in peer API responses.
type Status string

const (
	StatusAccepted  Status = "accepted"
	StatusDeclined  Status = "declined"
	StatusBusy      Status = "busy"
	StatusTimeout   Status = "timeout"
	StatusCancelled Status = "cancelled"
	StatusPending   Status = "pending"
	StatusReceiving Status = "receiving"
	StatusDone      Status = "done"
	StatusFailed    Status = "failed"
	StatusError     Status = "error"
)

// OfferResponse answers an Offer.
type OfferResponse struct {
	Status Status `json:"status"`           // accepted | declined | busy | timeout | cancelled | error
	Reason string `json:"reason,omitempty"` // human readable, shown to the sender
	Token  string `json:"token,omitempty"`  // upload token (files, accepted)
}

// UploadResponse answers PUT /api/v1/transfers/{id}/data.
type UploadResponse struct {
	Status   Status `json:"status"` // done | failed | cancelled | error
	Reason   string `json:"reason,omitempty"`
	Received int    `json:"received"` // number of files written
}

// StatusResponse answers GET /api/v1/transfers/{id}.
type StatusResponse struct {
	Status    Status `json:"status"` // pending | accepted | receiving | done | declined | failed | cancelled
	Reason    string `json:"reason,omitempty"`
	DoneBytes int64  `json:"done_bytes"`
	// SASCommit is the receiver's commitment to its verification nonce
	// (SASCommitment of it) while the transfer waits for the sender's nonce or for the
	// user's decision (status pending); empty otherwise.
	SASCommit string `json:"sas_commit,omitempty"`
	// SASNonce is the receiver's verification nonce (64 lowercase hex characters) once
	// the transfer shows as a prompt with its code (the sender revealed its nonce),
	// while it is pending; empty otherwise. Only the transfer's sender gets a status.
	SASNonce string `json:"sas_nonce,omitempty"`
}

// SASReveal is the body of POST /api/v1/transfers/{id}/sas (at most
// MaxSASRevealBytes): the sender's verification nonce.
type SASReveal struct {
	Nonce string `json:"nonce"`
}

// SASAnswer answers a SASReveal that the receiver took (HTTP 200): status "pending"
// and the receiver's verification nonce, given only once the receiver shows the
// prompt with its code. Other answers are {"status":"error","reason":…}.
type SASAnswer struct {
	Status   Status `json:"status"`
	Reason   string `json:"reason,omitempty"`
	SASNonce string `json:"sas_nonce,omitempty"`
}

// ItemSummary describes one top-level item of a transfer for display.
type ItemSummary struct {
	Name  string `json:"name"`
	Size  int64  `json:"size"`  // total bytes (recursive for directories)
	Dir   bool   `json:"dir"`   // true for folders
	Files int    `json:"files"` // number of regular files (1 for a single file)
}

// NewID returns a random 128-bit identifier as 32 lowercase hex characters.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("chimeralink: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// ValidID reports whether s looks like a NewID value.
func ValidID(s string) bool { return isLowerHex(s, 32) }

// ValidDeviceID reports whether s looks like a device ID (64 lowercase hex chars).
func ValidDeviceID(s string) bool { return isLowerHex(s, 64) }

// isLowerHex reports whether s consists of exactly n lowercase hex characters.
func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// fingerprintHexChars is how many hex characters of a device ID its fingerprint shows:
// 80 bits. Making another key whose device ID begins with the same 80 bits takes about
// 2^80 key generations, which is out of reach of key grinding.
const fingerprintHexChars = 20

// Fingerprint returns the fingerprint of a device ID that people compare out of band:
// its first fingerprintHexChars hex characters, uppercase, in groups of 4
// ("48B3 DFFC 1A2B 3C4D 9E8F"). "" for an ID that is shorter, or that doesn't begin
// with that many hex digits.
func Fingerprint(id string) string {
	if len(id) < fingerprintHexChars {
		return ""
	}
	var b strings.Builder
	b.Grow(fingerprintHexChars + fingerprintHexChars/4 - 1)
	for i := range fingerprintHexChars {
		c := id[i]
		switch {
		case c >= '0' && c <= '9', c >= 'A' && c <= 'F':
		case c >= 'a' && c <= 'f':
			c -= 'a' - 'A'
		default:
			return ""
		}
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// The verification code of a transfer is a short authentication string that neither
// device can steer, and that neither device learns before the other device's user
// can see it or the attempt fails in front of them:
//
//  1. A receiver that asks its user about an offer picks a random nonce Nr and gives
//     the sender only SASCommitment(Nr) (StatusResponse.SASCommit).
//  2. The sender picks a random nonce Ns, a new one for every commitment it gets, and
//     reveals it (SASReveal, POST TransferSASPath).
//  3. The receiver shows its prompt with SASCode(sender ID, receiver ID, Ns, Nr) and
//     only then answers with Nr (SASAnswer.SASNonce).
//  4. The sender checks Nr against the commitment and shows the same code. The
//     receiver uses the TLS-verified ID of the sender, the sender the pinned ID of the
//     receiver.
//
// The receiver is bound to Nr before it sees Ns, and the sender picks Ns knowing
// nothing about Nr, so however much either computes, the code is random. A sender
// learns the code only once the receiver's prompt shows it. A receiver learns it as
// soon as Ns arrives, but it can no longer change it: all it can do is make the
// transfer fail on the sender's screen (the sender reveals one nonce per transfer and
// never offers that transfer elsewhere once a receiver gave it a commitment). So a
// device in the middle matches the two codes it causes only by chance, one in a
// million per prompt the receiver's user is shown or failed send the sender's user
// sees.

// NewSASNonce returns a random verification nonce: 32 bytes as 64 lowercase hex
// characters.
func NewSASNonce() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("chimeralink: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// ValidSASValue reports whether s has the form of a verification nonce or commitment:
// 64 lowercase hex characters.
func ValidSASValue(s string) bool { return isLowerHex(s, 64) }

// SASCommitment returns the commitment to a verification nonce (its 64 lowercase hex
// characters): lowercase hex SHA-256("chimeralink-sas-commit-v1\n" + nonce).
func SASCommitment(nonce string) string {
	sum := sha256.Sum256([]byte("chimeralink-sas-commit-v1\n" + nonce))
	return hex.EncodeToString(sum[:])
}

// SASCode returns the 6-digit verification code ("482 913") of a transfer from the
// device IDs of its sender and receiver and their nonces (64 lowercase hex characters
// each): the first 8 bytes of SHA-256("chimeralink-sas-v1\n" + senderID + "\n" +
// receiverID + "\n" + senderNonce + "\n" + receiverNonce) as a big-endian number,
// modulo 1,000,000, zero-padded.
func SASCode(senderID, receiverID, senderNonce, receiverNonce string) string {
	sum := sha256.Sum256([]byte("chimeralink-sas-v1\n" + senderID + "\n" + receiverID + "\n" +
		senderNonce + "\n" + receiverNonce))
	n := binary.BigEndian.Uint64(sum[:8]) % 1000000
	s := fmt.Sprintf("%06d", n)
	return s[:3] + " " + s[3:]
}
