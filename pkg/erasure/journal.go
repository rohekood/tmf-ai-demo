package erasure

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Prefixes of the journal's object keys (PERSONAL_DATA.md 4.11).
const (
	RequestPrefix = "requests/"
	VoidPrefix    = "voids/"
)

var (
	refPattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

// ObjectAppender is the write side of the journal store, all a service's runtime credential may do:
// create an object, never read, overwrite or delete one. PutIfAbsent stores body under key unless
// the key already exists, and reports success in both cases (a retried append is idempotent); it
// returns only after the store has confirmed the write durably. The adapter for the decided store
// is s3journal.
type ObjectAppender interface {
	PutIfAbsent(ctx context.Context, key string, body []byte) error
}

// ObjectReader is the read side, held only by the replay command's read-only credential.
type ObjectReader interface {
	// List returns the keys under prefix, in any order.
	List(ctx context.Context, prefix string) ([]string, error)
	// Get returns the content of key.
	Get(ctx context.Context, key string) ([]byte, error)
}

// RequestEntry is one object under requests/: a committed erasure intent. IDEncrypted is the customer id
// encrypted with the ledger key of KeyVersion (AES-256-GCM, base64); Signature is the HMAC under the
// same key over every other field.
type RequestEntry struct {
	RequestID   string    `json:"request_id"`
	CustomerRef string    `json:"customer_ref"`
	IDEncrypted string    `json:"id_encrypted"`
	KeyVersion  string    `json:"key_version"`
	RequestedAt time.Time `json:"requested_at"`
	Signature   string    `json:"signature"`
}

// VoidEntry is one object under voids/: it cancels the request with the same request_id.
type VoidEntry struct {
	RequestID   string    `json:"request_id"`
	CustomerRef string    `json:"customer_ref"`
	Reason      string    `json:"reason"`
	VoidedBy    string    `json:"voided_by"`
	VoidedAt    time.Time `json:"voided_at"`
	KeyVersion  string    `json:"key_version"`
	Signature   string    `json:"signature"`
}

// RequestKey is the object key of a request entry: requests/<customer_ref>/<request_id>. It is fixed
// by the request, so a retried append writes the same key (idempotent).
func RequestKey(customerRef, requestID string) string {
	return RequestPrefix + customerRef + "/" + requestID
}

// VoidKey is the object key of a void entry: voids/<customer_ref>/<request_id>.
func VoidKey(customerRef, requestID string) string {
	return VoidPrefix + customerRef + "/" + requestID
}

// requestSigningInput is what a request entry's signature covers. A JSON array of the fields cannot
// be made ambiguous by a field that contains a separator.
func requestSigningInput(e RequestEntry) []byte {
	b, _ := json.Marshal([]string{"request", e.RequestID, e.CustomerRef, e.IDEncrypted, e.KeyVersion, e.RequestedAt.UTC().Format(time.RFC3339Nano)})
	return b
}

func voidSigningInput(e VoidEntry) []byte {
	b, _ := json.Marshal([]string{"void", e.RequestID, e.CustomerRef, e.Reason, e.VoidedBy, e.VoidedAt.UTC().Format(time.RFC3339Nano), e.KeyVersion})
	return b
}

func sign(ledgerKey, input []byte) string {
	m := hmac.New(sha256.New, subkey(ledgerKey, "sign"))
	m.Write(input)
	return hex.EncodeToString(m.Sum(nil))
}

func validSignature(ledgerKey, input []byte, signature string) bool {
	got, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	m := hmac.New(sha256.New, subkey(ledgerKey, "sign"))
	m.Write(input)
	return hmac.Equal(got, m.Sum(nil))
}

func gcm(ledgerKey []byte) cipher.AEAD {
	block, _ := aes.NewCipher(subkey(ledgerKey, "encrypt")) // a 32-byte key never fails
	aead, _ := cipher.NewGCM(block)                         // a 128-bit block never fails
	return aead
}

// seal encrypts the customer id; the request id, ref and key version are bound as associated data,
// so a ciphertext cannot be moved to another entry.
func seal(ledgerKey []byte, customerID, requestID, ref, version string) string {
	aead := gcm(ledgerKey)
	nonce := make([]byte, aead.NonceSize())
	_, _ = rand.Read(nonce) // never fails: crypto/rand.Read always fills the buffer (Go 1.24)
	ct := aead.Seal(nonce, nonce, []byte(customerID), []byte(requestID+"|"+ref+"|"+version))
	return base64.StdEncoding.EncodeToString(ct)
}

func open(ledgerKey []byte, sealed, requestID, ref, version string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	aead := gcm(ledgerKey)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", errors.New("id is not a sealed value")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(requestID+"|"+ref+"|"+version))
	if err != nil {
		return "", errors.New("id does not decrypt")
	}
	return string(plain), nil
}

// Writer appends entries to the journal with the service's append-only credential.
type Writer struct {
	keys  *Keys
	store ObjectAppender
	now   func() time.Time
}

// NewWriter writes through store with keys.
func NewWriter(keys *Keys, store ObjectAppender) *Writer {
	return &Writer{keys: keys, store: store, now: time.Now}
}

// AppendRequest appends the request entry of one erasure and returns once the store confirmed it. The
// caller does this only after authentication, authorisation and eligibility passed and immediately
// before the delete transaction (4.11 item 2); an error means the request fails and is retried,
// never that the delete goes on. The append is idempotent: requestID fixes the key, so a retry after
// a lost answer is safe. The entry holds the customer_ref and the id encrypted, never the id.
func (w *Writer) AppendRequest(ctx context.Context, requestID, customerID string) (RequestEntry, error) {
	if !w.keys.hasLedger() {
		return RequestEntry{}, ErrNoLedgerKey
	}
	if err := ValidateCustomerID(customerID); err != nil {
		return RequestEntry{}, err
	}
	if !requestIDPattern.MatchString(requestID) {
		return RequestEntry{}, fmt.Errorf("erasure journal: request id %q: want 1 to 128 letters, digits, dot, dash or underscore", requestID)
	}
	version := w.keys.current
	key := w.keys.ledger[version]
	e := RequestEntry{RequestID: requestID, CustomerRef: w.keys.CustomerRef(customerID), KeyVersion: version, RequestedAt: w.now().UTC()}
	e.IDEncrypted = seal(key, customerID, requestID, e.CustomerRef, version)
	e.Signature = sign(key, requestSigningInput(e))
	return e, w.put(ctx, RequestKey(e.CustomerRef, requestID), e)
}

// AppendVoid appends the signed void entry that cancels a request: automatically when the delete
// is refused for a reason that will not go away, or by the operator's erasure-void command (4.11
// item 2). reason and voidedBy must be named. A void is immutable and never undone: a wrongly voided
// request is re-issued as a new request with a new request id. Call it through GuardedVoid, so a
// void is refused once the delete has committed.
func (w *Writer) AppendVoid(ctx context.Context, requestID, customerRef, reason, voidedBy string) (VoidEntry, error) {
	switch {
	case !w.keys.hasLedger():
		return VoidEntry{}, ErrNoLedgerKey
	case !requestIDPattern.MatchString(requestID):
		return VoidEntry{}, fmt.Errorf("erasure journal: request id %q: want 1 to 128 letters, digits, dot, dash or underscore", requestID)
	case !refPattern.MatchString(customerRef):
		return VoidEntry{}, errors.New("erasure journal: customer_ref is not a hex HMAC-SHA-256")
	case strings.TrimSpace(reason) == "":
		return VoidEntry{}, errors.New("erasure journal: a void needs a reason")
	case strings.TrimSpace(voidedBy) == "":
		return VoidEntry{}, errors.New("erasure journal: a void needs voided_by")
	}
	version := w.keys.current
	e := VoidEntry{RequestID: requestID, CustomerRef: customerRef, Reason: reason, VoidedBy: voidedBy, VoidedAt: w.now().UTC(), KeyVersion: version}
	e.Signature = sign(w.keys.ledger[version], voidSigningInput(e))
	return e, w.put(ctx, VoidKey(customerRef, requestID), e)
}

func (w *Writer) put(ctx context.Context, key string, entry any) error {
	body, _ := json.Marshal(entry) // the entries are plain structs
	if err := w.store.PutIfAbsent(ctx, key, body); err != nil {
		return fmt.Errorf("erasure journal: append %s: %w", key, err)
	}
	return nil
}
