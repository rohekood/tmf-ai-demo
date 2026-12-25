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

// idVersion is the version byte that starts every id and is bound to the seal as additional
// data. A format change (or a new key scheme) takes the next value; Decode accepts only the
// versions it knows, so an id of another version, or of the unversioned first format, is unknown
// (404) rather than a failed authentication.
//
// Rule for the next version: the nonce is an HMAC (key label geo-address/id/siv) over the
// plaintext address only, so it does NOT cover this byte. A new id version must therefore derive
// a new SIV key (a new label per version) or include the version byte in the nonce HMAC input;
// otherwise two versions give the same nonce for the same plaintext under the same key. A
// (key, nonce) pair must never repeat across id versions: AES-GCM nonce reuse (here with
// different additional data) leaks the GHASH authentication key and enables forgery. Do it with
// the version bump,
// test first (see task gap-025-geo-address-id-version-nonce-bump).
const idVersion byte = 1

// The longest id a valid address can have, so Decode can refuse longer input before it does any
// base64 or AES work. Per field the worst case is maxFieldLen runes that JSON escapes to six
// bytes (such as "<" or a control character); the zip is at most 10 characters.
const (
	maxEscapedRuneLen = 6
	maxZipLen         = 10
	// maxAddressJSON: four free-text fields, the zip, and the braces, keys, quotes and commas
	// (57 bytes) rounded up to 64.
	maxAddressJSON = 4*maxFieldLen*maxEscapedRuneLen + maxZipLen + 64
	// MaxIDLen is the length cap of an id in characters: version byte, nonce, sealed address
	// and tag, as unpadded base64url. A valid id is at most a few characters shorter.
	MaxIDLen = (1 + gcmNonceSize + maxAddressJSON + gcmTagSize + 2) / 3 * 4
)

// Sizes of the GCM nonce and tag (the standard library's fixed values).
const (
	gcmNonceSize = 12
	gcmTagSize   = 16
)

// ErrWeakIDKey is returned for a secret shorter than MinIDKeyLen.
var ErrWeakIDKey = errors.New("address id key is too short")

// IDCodec is LEGACY: since the address register (gap-025-geo-address-persistence) the service
// issues random register ids (NewAddressID) and seals nothing new. The codec only opens the ids
// the first version of the service sealed, so they keep resolving (usecase.Address.Retrieve
// registers the address they carry); ID stays to build them in tests, and the codec goes when no
// such id is in use any more (task gap-025-geo-address-legacy-id-retire).
//
// It turned an address into its opaque id and back. The service kept no address table, so
// the id carried the address, but sealed: AES-256-GCM under a key derived from a secret. Nobody
// without the secret can read the street and number out of a URL or an access log, nor mint an
// id for an address that was never validated (a forged or altered id fails authentication).
//
// An id is base64url(version || nonce || ciphertext || tag): see idVersion and MaxIDLen.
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
	out := append([]byte{idVersion}, nonce...)
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(out, nonce, raw, []byte{idVersion}))
}

// Decode is the inverse of ID. An id that was not issued under this codec's secret, or that does
// not hold a valid normalized address, is unknown; so is one longer than MaxIDLen, which is
// refused before any decoding, and one of another version (or of the unversioned first format).
func (c IDCodec) Decode(id string) (Address, error) {
	if len(id) > MaxIDLen {
		return Address{}, ErrUnknownAddress
	}
	sealed, err := base64.RawURLEncoding.DecodeString(id)
	n := c.aead.NonceSize()
	if err != nil || len(sealed) < 1+n+c.aead.Overhead() || sealed[0] != idVersion {
		return Address{}, ErrUnknownAddress
	}
	raw, err := c.aead.Open(nil, sealed[1:1+n], sealed[1+n:], sealed[:1])
	if err != nil {
		return Address{}, ErrUnknownAddress
	}
	var a Address
	if err := json.Unmarshal(raw, &a); err != nil || a != a.Normalize() || len(Validate(a)) > 0 {
		return Address{}, ErrUnknownAddress
	}
	return a, nil
}
