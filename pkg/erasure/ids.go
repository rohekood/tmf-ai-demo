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

// CanonicalCustomerID returns the canonical form of a uuid customer id, lowercase and hyphenated,
// for exactly these inputs (hex digits in either case):
//
//	xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx           hyphenated
//	xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx               32 hex digits
//	{xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx}         braced, hyphenated
//	urn:uuid:xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx  the prefix in any case, hyphenated
//
// Anything else is returned as given. This is stricter than uuid.Parse, which ignores the first and
// last byte of any 38 byte value and so would turn "x<uuid>y", "[<uuid>]" or "{<uuid>]" into a real
// customer's id. The SQL canonical_customer_id / canonical_party_id functions of credit-check,
// agreement and party-management (migrations credit-check 000008, agreement 000008 and party-management 000020), and the Auth0 Action
// identity/auth0/actions/customer-id-claim.js, accept exactly the same set. Existing ledgers stay
// valid: a canonical id maps to itself, so every ref computed from one is unchanged.
func CanonicalCustomerID(id string) string {
	candidate := ""
	switch len(id) {
	case 32, 36:
		candidate = id
	case 38:
		if id[0] == '{' && id[37] == '}' {
			candidate = id[1:37]
		}
	case 45:
		if asciiEqualFold(id[:9], "urn:uuid:") {
			candidate = id[9:]
		}
	}
	if candidate == "" {
		return id
	}
	u, err := uuid.Parse(candidate) // exactly 32 hex or hyphenated here: no wrapped form reaches it
	if err != nil {
		return id
	}
	return u.String()
}

// asciiEqualFold reports whether a equals the lower case ASCII string lower of the same length, ignoring ASCII case only.
func asciiEqualFold(a, lower string) bool {
	for i := 0; i < len(a); i++ {
		c := a[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}
