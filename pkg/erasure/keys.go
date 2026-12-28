package erasure

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Environment variables of the kit (docs/PRODUCTION_SECRETS.md).
const (
	// EnvRefKey holds the key of the customer_ref HMAC (4.5), hex, at least 32 bytes.
	EnvRefKey = "ERASURE_REF_KEY"
	// EnvLedgerKey holds the current key of the erasure journal (4.11), hex, at least 32 bytes.
	EnvLedgerKey = "ERASURE_LEDGER_KEY"
	// EnvLedgerKeyVersion names the current ledger key; default DefaultKeyVersion.
	EnvLedgerKeyVersion = "ERASURE_LEDGER_KEY_VERSION"
	// EnvLedgerKeysPrevious lists the older ledger keys that may still decrypt entries, as
	// comma-separated version=hexkey pairs.
	EnvLedgerKeysPrevious = "ERASURE_LEDGER_KEYS_PREVIOUS"
	// EnvAppEnv is the variable that says whether this is production ("production" or "prod").
	EnvAppEnv = "APP_ENV"

	// DefaultKeyVersion is the ledger key version when EnvLedgerKeyVersion is unset.
	DefaultKeyVersion = "1"
	// MinKeyBytes is the shortest key accepted.
	MinKeyBytes = 32
)

// ErrKeysMissing is wrapped by the error LoadKeys and LoadConsumerKeys return in production when a key is unset.
var ErrKeysMissing = errors.New("erasure keys missing")

// ErrNoLedgerKey is returned by the journal writer and reader built from keys that hold no ledger key
// (LoadConsumerKeys).
var ErrNoLedgerKey = errors.New("erasure ledger key not loaded: use LoadKeys")

var keyVersionPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)

// devRefKey and devLedgerKey are the keys used outside production when the variables are unset, so
// a local compose run works without secrets. They are public: Keys.Insecure reports their use,
// and production refuses to start without real keys.
var (
	devRefKey    = sha256.Sum256([]byte("tmf-erasure-dev-ref-key: not a secret"))
	devLedgerKey = sha256.Sum256([]byte("tmf-erasure-dev-ledger-key: not a secret"))
)

// Keys holds the two erasure secrets. The zero value is unusable: build it with LoadKeys.
type Keys struct {
	ref      []byte
	ledger   map[string][]byte // key version -> key
	current  string
	insecure bool
}

// IsProduction reports whether an APP_ENV value names production ("production" or "prod", any case).
func IsProduction(appEnv string) bool {
	switch strings.ToLower(strings.TrimSpace(appEnv)) {
	case "production", "prod":
		return true
	}
	return false
}

// LoadConsumerKeys loads only ERASURE_REF_KEY, which is all a service that consumes
// evt.customer.deleted needs (the customer_ref of its tombstone and confirmation). The ledger key
// stays out of its environment. In production (APP_ENV=production or prod) a missing key is an error
// that wraps ErrKeysMissing: the service must not start its consumer without it. Elsewhere a missing
// key falls back to a public development key (Keys.Insecure is then true). A key that is set but not
// hex, or shorter than MinKeyBytes, is an error everywhere. The journal Writer and Reader refuse keys
// loaded this way (ErrNoLedgerKey).
func LoadConsumerKeys(getenv func(string) string) (*Keys, error) {
	production := IsProduction(getenv(EnvAppEnv))
	k := &Keys{ledger: map[string][]byte{}}
	var err error
	k.ref, err = loadKey(getenv, EnvRefKey, devRefKey[:], production, &k.insecure)
	if err != nil {
		return nil, err
	}
	return k, nil
}

// LoadKeys loads ERASURE_REF_KEY and the journal's ledger keys: customer-management and the replay
// command, the only ones that write or read the journal. Production and development behave as in
// LoadConsumerKeys, for both secrets. ERASURE_LEDGER_KEY_VERSION names the current ledger key and
// ERASURE_LEDGER_KEYS_PREVIOUS lists older ones.
func LoadKeys(getenv func(string) string) (*Keys, error) {
	k, err := LoadConsumerKeys(getenv)
	if err != nil {
		return nil, err
	}
	production := IsProduction(getenv(EnvAppEnv))
	k.current = DefaultKeyVersion
	if v := strings.TrimSpace(getenv(EnvLedgerKeyVersion)); v != "" {
		if !keyVersionPattern.MatchString(v) {
			return nil, fmt.Errorf("%s %q: want 1 to 32 letters, digits, dot, dash or underscore", EnvLedgerKeyVersion, v)
		}
		k.current = v
	}
	cur, err := loadKey(getenv, EnvLedgerKey, devLedgerKey[:], production, &k.insecure)
	if err != nil {
		return nil, err
	}
	k.ledger[k.current] = cur
	for _, pair := range strings.Split(getenv(EnvLedgerKeysPrevious), ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		version, hexKey, ok := strings.Cut(pair, "=")
		version = strings.TrimSpace(version)
		if !ok || !keyVersionPattern.MatchString(version) {
			return nil, fmt.Errorf("%s: %q is not version=hexkey", EnvLedgerKeysPrevious, version)
		}
		if _, dup := k.ledger[version]; dup {
			return nil, fmt.Errorf("%s: version %q is already the current key or listed twice", EnvLedgerKeysPrevious, version)
		}
		key, err := decodeKey(EnvLedgerKeysPrevious, hexKey)
		if err != nil {
			return nil, err
		}
		k.ledger[version] = key
	}
	return k, nil
}

func loadKey(getenv func(string) string, name string, dev []byte, production bool, insecure *bool) ([]byte, error) {
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		if production {
			return nil, fmt.Errorf("%w: %s is required with %s=production", ErrKeysMissing, name, EnvAppEnv)
		}
		*insecure = true
		return dev, nil
	}
	return decodeKey(name, v)
}

func decodeKey(name, v string) ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(v))
	if err != nil {
		return nil, fmt.Errorf("%s is not hex", name)
	}
	if len(key) < MinKeyBytes {
		return nil, fmt.Errorf("%s is %d bytes, want at least %d (64 hex characters)", name, len(key), MinKeyBytes)
	}
	return key, nil
}

// Insecure reports that at least one key is the public development key.
func (k *Keys) Insecure() bool { return k.insecure }

// KeyVersion is the version recorded in the journal entries written now.
func (k *Keys) KeyVersion() string { return k.current }

// CustomerRef returns hex(HMAC-SHA-256(customerID, ERASURE_REF_KEY)): the value that stands for the
// customer in the tombstone ledger, the confirmation event and the journal (4.5). It is never the id.
func (k *Keys) CustomerRef(customerID string) string {
	m := hmac.New(sha256.New, k.ref)
	m.Write([]byte(customerID))
	return hex.EncodeToString(m.Sum(nil))
}

// subkey derives a purpose-bound key from a ledger key, so the encryption key and the signing key
// are never the raw secret.
func subkey(ledgerKey []byte, purpose string) []byte {
	m := hmac.New(sha256.New, ledgerKey)
	m.Write([]byte("tmf-erasure-journal/" + purpose))
	return m.Sum(nil)
}

// ledgerKey returns the ledger key of a version, or false when the version is unknown.
func (k *Keys) ledgerKey(version string) ([]byte, bool) {
	key, ok := k.ledger[version]
	return key, ok
}

// hasLedger reports whether the ledger keys were loaded (LoadKeys, not LoadConsumerKeys).
func (k *Keys) hasLedger() bool { return len(k.ledger) > 0 }
