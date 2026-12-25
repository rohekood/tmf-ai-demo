package domain

import "encoding/base64"

// SealRaw seals arbitrary plaintext the way ID does, so tests can build ids that authenticate
// but hold something other than a valid normalized address.
func (c IDCodec) SealRaw(raw []byte) string {
	nonce := make([]byte, c.aead.NonceSize())
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(nonce, nonce, raw, nil))
}
