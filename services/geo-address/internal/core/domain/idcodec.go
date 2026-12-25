package domain

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
)

// MinIDKeyLen is the shortest secret NewIDCodec accepts, in bytes.
const MinIDKeyLen = 16

// ErrWeakIDKey is returned for a secret shorter than MinIDKeyLen.
var ErrWeakIDKey = errors.New("address id key is too short")

// IDCodec turns an address into its opaque id and back. The service keeps no address table, so
// the id carries the address, but sealed: AES-256-GCM under a key derived from a secret. Nobody
// without the secret can read the street and number out of a URL or an access log, nor mint an
// id for an address that was never validated (a forged or altered id fails authentication).
//
// The id is deterministic: the nonce is an HMAC of the address (a synthetic IV, so a nonce is
// never reused for two different addresses), which makes the same address always get the same
// id and leaks nothing but that equality. Replicas that share the secret share the ids; a new
// secret invalidates every id issued under the old one.
type IDCodec struct {
	aead   cipher.AEAD
	sivKey []byte
}

// NewIDCodec derives the encryption and nonce keys from secret.
func NewIDCodec(secret []byte) (IDCodec, error) {
	if len(secret) < MinIDKeyLen {
		return IDCodec{}, ErrWeakIDKey
	}
	// A 32-byte key always yields a valid AES block and GCM, so neither constructor can fail.
	block, _ := aes.NewCipher(derive(secret, "geo-address/id/enc"))
	aead, _ := cipher.NewGCM(block)
	return IDCodec{aead: aead, sivKey: derive(secret, "geo-address/id/siv")}, nil
}

func derive(secret []byte, label string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(label))
	return m.Sum(nil)
}

// ID returns the opaque id of a (which must already be normalized).
func (c IDCodec) ID(a Address) string {
	raw, _ := json.Marshal(a) // a struct of strings always marshals
	m := hmac.New(sha256.New, c.sivKey)
	m.Write(raw)
	nonce := m.Sum(nil)[:c.aead.NonceSize()]
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(nonce, nonce, raw, nil))
}

// Decode is the inverse of ID. An id that was not issued under this codec's secret, or that does
// not hold a valid normalized address, is unknown.
func (c IDCodec) Decode(id string) (Address, error) {
	sealed, err := base64.RawURLEncoding.DecodeString(id)
	n := c.aead.NonceSize()
	if err != nil || len(sealed) < n+c.aead.Overhead() {
		return Address{}, ErrUnknownAddress
	}
	raw, err := c.aead.Open(nil, sealed[:n], sealed[n:], nil)
	if err != nil {
		return Address{}, ErrUnknownAddress
	}
	var a Address
	if err := json.Unmarshal(raw, &a); err != nil || a != a.Normalize() || len(Validate(a)) > 0 {
		return Address{}, ErrUnknownAddress
	}
	return a, nil
}
