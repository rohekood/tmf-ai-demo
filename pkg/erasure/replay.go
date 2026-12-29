package erasure

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
)

// Request is a request entry that passed every check, with the customer id decrypted.
type Request struct {
	RequestID   string
	CustomerRef string
	CustomerID  string
	RequestedAt time.Time
	KeyVersion  string
}

// Rejection is an object under requests/ or voids/ that replay ignored, and why. Replay alerts on
// each one: it is an unsigned or tampered object, a key version this deployment does not know, or
// an object whose key does not match its content.
type Rejection struct {
	Key    string
	Reason string
}

// ReplaySet is what the replay command reads from the journal.
type ReplaySet struct {
	// Requests are the signed request entries that no valid void cancels, oldest first: replay
	// erases each of them.
	Requests []Request
	// Voided are the signed request entries a valid void cancels: replay skips them.
	Voided []Request
	// Rejected are the objects ignored; none of them suppresses or causes an erasure.
	Rejected []Rejection
}

// Reader reads the journal with the replay command's read-only credential.
type Reader struct {
	keys    *Keys
	store   ObjectReader
	onAlert func(Rejection)
}

// NewReader reads through store with keys. Every rejected object is passed to alert (nil logs it at
// error level), so an object planted under requests/ or voids/ is noticed.
func NewReader(keys *Keys, store ObjectReader, alert func(Rejection)) *Reader {
	if alert == nil {
		alert = func(r Rejection) {
			slog.Error("erasure journal: object ignored", "key", r.Key, "reason", r.Reason)
		}
	}
	return &Reader{keys: keys, store: store, onAlert: alert}
}

// Replay lists every request and void entry, verifies each signature and returns what is to be
// replayed (PERSONAL_DATA.md 4.11 item 4). A listing or read failure is an error: replay never
// proceeds on a partial journal. An object that fails verification is ignored and alerted, never
// an error, so one planted object cannot stop a restore. A void counts only when its signature is
// valid and its customer_ref and request_id match its object key; it cancels the request with the
// same key. A foreign or unsigned void therefore suppresses nothing.
func (r *Reader) Replay(ctx context.Context) (*ReplaySet, error) {
	if !r.keys.hasLedger() {
		return nil, ErrNoLedgerKey
	}
	set := &ReplaySet{}
	reject := func(key, reason string) {
		rej := Rejection{Key: key, Reason: reason}
		set.Rejected = append(set.Rejected, rej)
		r.onAlert(rej)
	}
	voided, err := r.readVoids(ctx, reject)
	if err != nil {
		return nil, err
	}
	keys, err := r.store.List(ctx, RequestPrefix)
	if err != nil {
		return nil, fmt.Errorf("erasure journal: list requests: %w", err)
	}
	sort.Strings(keys)
	for _, key := range keys {
		body, err := r.store.Get(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("erasure journal: read %s: %w", key, err)
		}
		req, reason := r.verifyRequest(key, body)
		switch {
		case reason != "":
			reject(key, reason)
		case voided[strings.TrimPrefix(key, RequestPrefix)]:
			set.Voided = append(set.Voided, req)
		default:
			set.Requests = append(set.Requests, req)
		}
	}
	for _, list := range [][]Request{set.Requests, set.Voided} {
		sort.SliceStable(list, func(i, j int) bool { return list[i].RequestedAt.Before(list[j].RequestedAt) })
	}
	return set, nil
}

// readVoids returns the "<customer_ref>/<request_id>" of every valid void.
func (r *Reader) readVoids(ctx context.Context, reject func(key, reason string)) (map[string]bool, error) {
	keys, err := r.store.List(ctx, VoidPrefix)
	if err != nil {
		return nil, fmt.Errorf("erasure journal: list voids: %w", err)
	}
	voided := map[string]bool{}
	for _, key := range keys {
		body, err := r.store.Get(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("erasure journal: read %s: %w", key, err)
		}
		if reason := r.verifyVoid(key, body); reason != "" {
			reject(key, reason)
			continue
		}
		voided[strings.TrimPrefix(key, VoidPrefix)] = true
	}
	return voided, nil
}

// verifyRequest returns the request, or the reason the object is not a valid one.
func (r *Reader) verifyRequest(key string, body []byte) (Request, string) {
	var e RequestEntry
	if err := json.Unmarshal(body, &e); err != nil {
		return Request{}, "not a request entry: " + err.Error()
	}
	if !refPattern.MatchString(e.CustomerRef) || !requestIDPattern.MatchString(e.RequestID) || key != RequestKey(e.CustomerRef, e.RequestID) {
		return Request{}, "object key does not match request_id and customer_ref"
	}
	ledgerKey, ok := r.keys.ledgerKey(e.KeyVersion)
	if !ok {
		return Request{}, fmt.Sprintf("unknown key_version %q", e.KeyVersion)
	}
	if !validSignature(ledgerKey, requestSigningInput(e), e.Signature) {
		return Request{}, "signature missing or invalid"
	}
	id, err := open(ledgerKey, e.IDEncrypted, e.RequestID, e.CustomerRef, e.KeyVersion)
	if err != nil {
		return Request{}, err.Error()
	}
	if r.keys.CustomerRef(id) != e.CustomerRef {
		return Request{}, "customer_ref is not the HMAC of the id"
	}
	return Request{RequestID: e.RequestID, CustomerRef: e.CustomerRef, CustomerID: id, RequestedAt: e.RequestedAt.UTC(), KeyVersion: e.KeyVersion}, ""
}

// verifyVoid returns "" for a valid void, else the reason it is ignored.
func (r *Reader) verifyVoid(key string, body []byte) string {
	var e VoidEntry
	if err := json.Unmarshal(body, &e); err != nil {
		return "not a void entry: " + err.Error()
	}
	if !refPattern.MatchString(e.CustomerRef) || !requestIDPattern.MatchString(e.RequestID) || key != VoidKey(e.CustomerRef, e.RequestID) {
		return "object key does not match request_id and customer_ref"
	}
	ledgerKey, ok := r.keys.ledgerKey(e.KeyVersion)
	if !ok {
		return fmt.Sprintf("unknown key_version %q", e.KeyVersion)
	}
	if !validSignature(ledgerKey, voidSigningInput(e), e.Signature) {
		return "signature missing or invalid"
	}
	return ""
}
