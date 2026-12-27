package http

import (
	"net/http"
	"sync"
	"time"

	"tmf/pkg/rabbitmq"
)

const (
	// callerCustomerTTL is how long a resolved caller -> customer id is reused. The order status
	// page polls every 3 s, so 30 s turns ten lookups of two RPCs each into one; a customer that
	// changes for a subject is picked up within it.
	callerCustomerTTL = 30 * time.Second
	// callerCustomerMaxEntries bounds the cache: when it is full the expired entries go first, then
	// an arbitrary live one, so memory never grows with the number of distinct callers.
	callerCustomerMaxEntries = 1024
)

type callerCustomerEntry struct {
	customerID string
	expires    time.Time
}

// callerCustomerCache remembers the customer id a verified caller resolved to, for the short
// status-poll hot path only. It holds only found customers (a caller with none is looked up again, so
// provisioning shows on the next poll) and is keyed by token subject plus verified email, never by
// the raw token: another subject, or the same subject under a changed email, can never be served
// someone else's entry. It stores ids, nothing from the token itself.
//
// The token issuer is not part of the key, and that is safe only because the uncached lookup
// (resolveCallerCustomerID) uses the verified email alone: the cached value is a function of the
// email, so two issuers sharing a subject cannot see different customers. If the lookup ever uses
// the subject (or anything else the issuer scopes), add the issuer to the key.
//
// Staleness: an entry lives callerCustomerTTL, so a customer link that changed or was revoked is
// still honoured for up to that long on the status poll. The saga's own customer is compared with
// the cached id on every poll, so a stale entry can only show the saga to the customer it was
// started for.
type callerCustomerCache struct {
	mu      sync.Mutex
	entries map[string]callerCustomerEntry
	now     func() time.Time
}

func newCallerCustomerCache() *callerCustomerCache {
	return &callerCustomerCache{entries: map[string]callerCustomerEntry{}, now: time.Now}
}

func (c *callerCustomerCache) get(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !c.now().Before(e.expires) {
		return "", false
	}
	return e.customerID, true
}

func (c *callerCustomerCache) put(key, customerID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= callerCustomerMaxEntries {
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= callerCustomerMaxEntries {
			for k := range c.entries { // all live: drop one to make room
				delete(c.entries, k)
				break
			}
		}
	}
	c.entries[key] = callerCustomerEntry{customerID: customerID, expires: now.Add(callerCustomerTTL)}
}

// resolveCallerCustomerIDCached is resolveCallerCustomerID with the result reused for
// callerCustomerTTL, for the endpoint a page polls. The request has already passed the auth
// middleware, so the token is valid and the subject and email on its context are verified; a request
// with no subject (or no verified email) is never cached and falls through to the uncached path,
// which fails closed.
func (h *MeHandler) resolveCallerCustomerIDCached(w http.ResponseWriter, r *http.Request) (id string, found, ok bool) {
	sub, _ := r.Context().Value(rabbitmq.ContextKeyUser).(string)
	email, verified := h.resolveEmail(r)
	if sub == "" || !verified {
		return h.resolveCallerCustomerID(w, r)
	}
	key := sub + "\x00" + email
	if cached, hit := h.customers.get(key); hit {
		return cached, true, true
	}
	id, found, ok = h.resolveCallerCustomerID(w, r)
	if ok && found {
		h.customers.put(key, id)
	}
	return id, found, ok
}
