// Package identity manages this device's cryptographic identity: an ECDSA P-256 key
// and a long-lived self-signed certificate. The device ID is the SHA-256 fingerprint
// of the certificate's SubjectPublicKeyInfo.
//
// Exported API is frozen (see docs/SPEC.md §2.1).
package identity

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	fileName    = "identity.pem"
	badSuffix   = ".bad"
	certYears   = 20
	backdate    = 24 * time.Hour
	maxFileSize = 1 << 20 // an identity file is ~1 KiB; anything this large is corrupt
)

// Identity is this device's key pair and certificate.
type Identity struct {
	// Certificate is ready for tls.Config.Certificates (Leaf is populated).
	Certificate tls.Certificate
	// ID is the lowercase hex SHA-256 of the certificate's SubjectPublicKeyInfo DER.
	ID string
}

// LoadOrCreate loads <dir>/identity.pem (PEM: "EC PRIVATE KEY" or "PRIVATE KEY" block
// plus "CERTIFICATE" block). If the file does not exist it creates dir (0700), a new
// ECDSA P-256 key and self-signed certificate (CN "ChimeraLink <first 8 of ID>",
// NotBefore now-24h, NotAfter now+20y, random 128-bit serial, KeyUsage DigitalSignature,
// ExtKeyUsage ServerAuth+ClientAuth) and writes the file atomically with mode 0600.
// If the file exists but is corrupt, it is renamed to identity.pem.bad and a new
// identity is created.
func LoadOrCreate(dir string) (*Identity, error) {
	if dir == "" {
		return nil, errors.New("identity: empty config directory")
	}
	path := filepath.Join(dir, fileName)
	data, err := readLimited(path)
	switch {
	case err == nil || errors.Is(err, errTooLarge):
		perr := err
		if perr == nil {
			id, err := parse(data)
			if err == nil {
				return id, nil
			}
			perr = err
		}
		// Corrupt: keep the old file for inspection and start over.
		if rerr := os.Rename(path, path+badSuffix); rerr != nil {
			return nil, fmt.Errorf("identity: %s is corrupt (%v) and could not be moved aside: %w", path, perr, rerr)
		}
	case errors.Is(err, fs.ErrNotExist):
		// First run.
	default:
		return nil, fmt.Errorf("identity: read %s: %w", path, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("identity: create directory: %w", err)
	}
	pemData, err := generate()
	if err != nil {
		return nil, err
	}
	id, err := parse(pemData)
	if err != nil {
		return nil, fmt.Errorf("identity: generated identity is invalid: %w", err)
	}
	if err := writeFileAtomic(path, pemData, 0o600); err != nil {
		return nil, fmt.Errorf("identity: write %s: %w", path, err)
	}
	return id, nil
}

// FingerprintCert returns the device ID for a certificate:
// lowercase hex SHA-256 of c.RawSubjectPublicKeyInfo.
func FingerprintCert(c *x509.Certificate) string {
	if c == nil {
		return ""
	}
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// FingerprintDER parses a DER certificate and returns FingerprintCert of it.
func FingerprintDER(der []byte) (string, error) {
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return "", fmt.Errorf("identity: parse certificate: %w", err)
	}
	return FingerprintCert(c), nil
}

// ShortID formats the first 8 hex characters of a device ID as "XXXX-XXXX" (uppercase).
// Returns the input unchanged if it is shorter than 8 characters.
func ShortID(id string) string {
	if len(id) < 8 {
		return id
	}
	head := id[:8]
	for i := 0; i < len(head); i++ {
		if head[i] >= 0x80 {
			return id // not an ID; never split a multi-byte rune
		}
	}
	head = strings.ToUpper(head)
	return head[:4] + "-" + head[4:]
}

var errTooLarge = errors.New("identity file is implausibly large")

// readLimited reads a small file, refusing anything implausibly large (errTooLarge).
func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFileSize {
		return nil, errTooLarge
	}
	return data, nil
}

// parse decodes the PEM file contents into an Identity, validating that the key
// matches the certificate.
func parse(data []byte) (*Identity, error) {
	var certDER, keyDER []byte
	var keyType string
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		switch block.Type {
		case "CERTIFICATE":
			if certDER == nil {
				certDER = block.Bytes
			}
		case "EC PRIVATE KEY", "PRIVATE KEY":
			if keyDER == nil {
				keyDER, keyType = block.Bytes, block.Type
			}
		}
	}
	if certDER == nil {
		return nil, errors.New("no CERTIFICATE block")
	}
	if keyDER == nil {
		return nil, errors.New("no private key block")
	}
	leaf, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	key, err := parseKey(keyType, keyDER)
	if err != nil {
		return nil, err
	}
	if !publicKeysEqual(key.Public(), leaf.PublicKey) {
		return nil, errors.New("private key does not match certificate")
	}
	return &Identity{
		Certificate: tls.Certificate{
			Certificate: [][]byte{certDER},
			PrivateKey:  key,
			Leaf:        leaf,
		},
		ID: FingerprintCert(leaf),
	}, nil
}

func parseKey(blockType string, der []byte) (crypto.Signer, error) {
	if blockType == "EC PRIVATE KEY" {
		k, err := x509.ParseECPrivateKey(der)
		if err != nil {
			return nil, fmt.Errorf("parse EC private key: %w", err)
		}
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("parse PKCS#8 private key: %w", err)
	}
	signer, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("unsupported private key type %T", k)
	}
	return signer, nil
}

func publicKeysEqual(a, b crypto.PublicKey) bool {
	type equaler interface{ Equal(crypto.PublicKey) bool }
	ea, ok := a.(equaler)
	return ok && ea.Equal(b)
}

// generate creates a fresh key and self-signed certificate and returns them PEM encoded.
func generate() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("identity: generate key: %w", err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("identity: marshal public key: %w", err)
	}
	sum := sha256.Sum256(spki)
	id := hex.EncodeToString(sum[:])

	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "ChimeraLink " + id[:8]},
		NotBefore:             now.Add(-backdate),
		NotAfter:              now.AddDate(certYears, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("identity: create certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("identity: marshal private key: %w", err)
	}
	var out bytes.Buffer
	if err := pem.Encode(&out, &pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}); err != nil {
		return nil, err
	}
	if err := pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: certDER}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// randomSerial returns a uniformly random positive serial of at most 128 bits.
func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	for {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return nil, fmt.Errorf("identity: random serial: %w", err)
		}
		if n.Sign() > 0 {
			return n, nil
		}
	}
}

// writeFileAtomic writes data to a temporary file in the same directory, syncs it and
// renames it over path, so readers never observe a partially written file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".identity-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	// os.CreateTemp already uses 0600; Chmod makes the mode explicit (a no-op
	// beyond the read-only bit on Windows).
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}
