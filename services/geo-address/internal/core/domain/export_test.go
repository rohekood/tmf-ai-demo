package domain

import "encoding/base64"

// SealRaw seals arbitrary plaintext the way ID does, so tests can build ids that authenticate
// but hold something other than a valid normalized address.
func (c IDCodec) SealRaw(raw []byte) string {
	return c.SealVersion(idVersion, raw)
}

// SealVersion seals raw under an arbitrary version byte, bound as additional data like ID does.
func (c IDCodec) SealVersion(version byte, raw []byte) string {
	nonce := make([]byte, c.aead.NonceSize())
	out := append([]byte{version}, nonce...)
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(out, nonce, raw, []byte{version}))
}

// SealLegacy seals raw in the unversioned format of the previous release (nonce first, no
// additional data).
func (c IDCodec) SealLegacy(raw []byte) string {
	nonce := make([]byte, c.aead.NonceSize())
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(nonce, nonce, raw, nil))
}

// IDVersion is the version byte of the current id format.
const IDVersion = idVersion
