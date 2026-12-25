package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"

	"github.com/google/uuid"
)

// NewAddressID returns the id of a newly registered address: a random (version 4) UUID in its
// canonical lowercase form. It is drawn from the system's random source and is unrelated to the
// address, so it reveals nothing about it and cannot be derived from it or guessed.
func NewAddressID() string { return uuid.NewString() }

// IsAddressID reports whether s is an id NewAddressID can have returned in form: the canonical
// 36-character lowercase UUID, and nothing else (no braces, no URN prefix, no upper case, no
// missing hyphens). Whether a register holds it is another question.
func IsAddressID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// Key identifies a normalized address in the register: the SHA-256 of its fields, each prefixed
// with its length so that no two different addresses give the same input (street "a" and number
// "bc" never collide with street "ab" and number "c"). Two spellings that differ only in case
// are different addresses; the register does no fuzzy matching (a gazetteer will).
func (a Address) Key() string {
	h := sha256.New()
	for _, f := range []string{a.Street, a.Number, a.City, a.Zip, a.Country} {
		_, _ = h.Write([]byte(strconv.Itoa(len(f)) + ":" + f))
	}
	return hex.EncodeToString(h.Sum(nil))
}
