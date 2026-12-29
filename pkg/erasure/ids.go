package erasure

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	// TombstonePrefix starts every tombstone id.
	TombstonePrefix = "erased-"
	// MaxCustomerIDLength is the longest customer id (in characters) a consumer accepts
	// (PERSONAL_DATA.md 4.3).
	MaxCustomerIDLength = 255
)

// ErrInvalidCustomerID is wrapped by every ValidateCustomerID failure.
var ErrInvalidCustomerID = errors.New("invalid customer id")

// NewTombstoneID returns a fresh random tombstone id, erased-<uuid v4>. It is generated once per
// erase transaction and applied to every table of the service (4.4); it is never derived from the
// customer id, so two services' tombstones of one customer cannot be linked.
func NewTombstoneID() string {
	return TombstonePrefix + uuid.New().String()
}

// IsTombstoneID reports whether id is shaped like NewTombstoneID's result.
func IsTombstoneID(id string) bool {
	rest, ok := strings.CutPrefix(id, TombstonePrefix)
	if !ok {
		return false
	}
	u, err := uuid.Parse(rest)
	return err == nil && u.Version() == 4 && rest == u.String()
}

// ValidateCustomerID rejects a blank id and an id longer than MaxCustomerIDLength characters.
func ValidateCustomerID(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("%w: blank", ErrInvalidCustomerID)
	}
	if n := utf8.RuneCountInString(id); n > MaxCustomerIDLength {
		return fmt.Errorf("%w: %d characters, at most %d", ErrInvalidCustomerID, n, MaxCustomerIDLength)
	}
	return nil
}

// CanonicalCustomerID returns the canonical form of a uuid customer id, lowercase and hyphenated
// (uuid.Parse(id).String()), whatever form it arrived in (upper case, braced, urn:uuid:,
// unhyphenated). An id that is not a uuid is returned as given. Existing ledgers stay valid: a
// canonical id maps to itself, so every ref computed from one before this change is unchanged.
func CanonicalCustomerID(id string) string {
	if u, err := uuid.Parse(id); err == nil {
		return u.String()
	}
	return id
}
