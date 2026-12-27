package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/auth"
)

const statusPath = "/api/orders/saga/11111111-1111-4111-8111-111111111111"

// asSubject is asCaller with the token subject the auth middleware puts on the context.
func asSubject(req *http.Request, sub, email string) *http.Request {
	ctx := context.WithValue(req.Context(), rabbitmq.ContextKeyUser, sub)
	return req.WithContext(auth.ContextWithEmail(ctx, email))
}

// countingOrderHandler serves status polls for sagas of sagaCustomer and counts every RPC by key.
type countingOrderHandler struct {
	mux      *http.ServeMux
	h        *OrderHandler
	mu       sync.Mutex
	calls    map[string]int
	customer string // what the customer search answers
	party    string // what the party search answers ("" = no party)
}

func newCountingOrderHandler(sagaCustomer string) *countingOrderHandler {
	c := &countingOrderHandler{calls: map[string]int{}, customer: "cust1", party: "party1"}
	c.h = NewOrderHandler(&MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.calls[key]++
		switch key {
		case queryPartySearch:
			if c.party == "" {
				return []byte(`[]`), nil
			}
			return []byte(`[{"id":"` + c.party + `"}]`), nil
		case queryCustomerSearch:
			return []byte(`[{"id":"` + c.customer + `"}]`), nil
		}
		return []byte(`{"id":"s","status":"FAILED","payload":{"customerId":"` + sagaCustomer + `"}}`), nil
	}})
	c.mux = http.NewServeMux()
	c.h.RegisterRoutes(c.mux)
	return c
}

func (c *countingOrderHandler) poll(sub, email string) int {
	w := httptest.NewRecorder()
	c.mux.ServeHTTP(w, asSubject(httptest.NewRequest("GET", statusPath, nil), sub, email))
	return w.Code
}

func (c *countingOrderHandler) rpcs() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.calls {
		n += v
	}
	return n
}

// Before the cache every poll cost three RPCs (party, customer, saga); now the lookups are paid once.
func TestStatusPoll_ResolvesTheCallerOncePerTTL(t *testing.T) {
	c := newCountingOrderHandler("cust1")
	for i := 0; i < 10; i++ {
		if code := c.poll("auth0|a", "a@example.test"); code != http.StatusOK {
			t.Fatalf("poll %d: status %d", i, code)
		}
	}
	if c.calls[queryPartySearch] != 1 || c.calls[queryCustomerSearch] != 1 || c.calls[queryPocvSagaGet] != 10 {
		t.Errorf("rpc counts = %v, want 1 party, 1 customer, 10 saga over 10 polls", c.calls)
	}
}

func TestStatusPoll_CacheExpiresAfterTTL(t *testing.T) {
	c := newCountingOrderHandler("cust1")
	now := time.Now()
	c.h.me.customers.now = func() time.Time { return now }
	c.poll("auth0|a", "a@example.test")
	now = now.Add(callerCustomerTTL - time.Second)
	c.poll("auth0|a", "a@example.test")
	if c.calls[queryPartySearch] != 1 {
		t.Fatalf("within the TTL: party lookups = %d, want 1", c.calls[queryPartySearch])
	}
	now = now.Add(2 * time.Second)
	c.poll("auth0|a", "a@example.test")
	if c.calls[queryPartySearch] != 2 {
		t.Errorf("after the TTL: party lookups = %d, want 2", c.calls[queryPartySearch])
	}
}

// One caller's cached customer must never be served to another subject, nor to the same subject
// under a different verified email.
func TestStatusPoll_CacheIsKeyedBySubjectAndEmail(t *testing.T) {
	c := newCountingOrderHandler("cust1")
	if code := c.poll("auth0|a", "a@example.test"); code != http.StatusOK {
		t.Fatalf("owner: %d", code)
	}
	// Another subject resolves on its own (to a different customer) and is refused the saga.
	c.customer = "cust2"
	if code := c.poll("auth0|b", "b@example.test"); code != http.StatusNotFound {
		t.Errorf("other subject: status %d, want 404", code)
	}
	if c.calls[queryPartySearch] != 2 {
		t.Errorf("other subject must resolve itself: party lookups = %d", c.calls[queryPartySearch])
	}
	// The first subject is still served from its own entry.
	if code := c.poll("auth0|a", "a@example.test"); code != http.StatusOK {
		t.Errorf("owner again: %d", code)
	}
	// Same subject, email changed: the entry is not reused.
	c.poll("auth0|a", "changed@example.test")
	if c.calls[queryPartySearch] != 3 {
		t.Errorf("a changed email must re-resolve: party lookups = %d, want 3", c.calls[queryPartySearch])
	}
}

// Only a resolved customer is cached: a caller with no customer yet is looked up again, so
// provisioning takes effect on the next poll.
func TestStatusPoll_NoCustomerIsNotCached(t *testing.T) {
	c := newCountingOrderHandler("cust1")
	c.party = ""
	for i := 0; i < 2; i++ {
		if code := c.poll("auth0|a", "a@example.test"); code != http.StatusNotFound {
			t.Fatalf("status %d, want 404", code)
		}
	}
	if c.calls[queryPartySearch] != 2 {
		t.Errorf("party lookups = %d, want 2", c.calls[queryPartySearch])
	}
	c.party = "party1"
	if code := c.poll("auth0|a", "a@example.test"); code != http.StatusOK {
		t.Errorf("after provisioning: %d", code)
	}
}

func TestStatusPoll_NoVerifiedEmailFailsClosedAndCachesNothing(t *testing.T) {
	c := newCountingOrderHandler("cust1")
	// A request with a subject but no verified email fails closed and caches nothing.
	req := httptest.NewRequest("GET", statusPath, nil)
	req = req.WithContext(context.WithValue(req.Context(), rabbitmq.ContextKeyUser, "auth0|a"))
	w := httptest.NewRecorder()
	c.mux.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || c.rpcs() != 0 || len(c.h.me.customers.entries) != 0 {
		t.Errorf("status %d, rpcs %d, entries %d", w.Code, c.rpcs(), len(c.h.me.customers.entries))
	}
}

func TestStatusPoll_WithoutSubjectIsNeverCached(t *testing.T) {
	c := newCountingOrderHandler("cust1")
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		c.mux.ServeHTTP(w, asCaller(httptest.NewRequest("GET", statusPath, nil)))
		if w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
	}
	if c.calls[queryPartySearch] != 2 || len(c.h.me.customers.entries) != 0 {
		t.Errorf("party lookups = %d, entries = %d", c.calls[queryPartySearch], len(c.h.me.customers.entries))
	}
}

func TestCallerCustomerCache_IsBounded(t *testing.T) {
	now := time.Now()
	cache := &callerCustomerCache{entries: map[string]callerCustomerEntry{}, now: func() time.Time { return now }}
	for i := 0; i < callerCustomerMaxEntries; i++ {
		cache.put(strconv.Itoa(i), "c")
	}
	if len(cache.entries) != callerCustomerMaxEntries {
		t.Fatalf("entries = %d", len(cache.entries))
	}
	// Full of live entries: one is evicted to admit the next.
	cache.put("extra", "c")
	if len(cache.entries) != callerCustomerMaxEntries {
		t.Errorf("live-full put: entries = %d, want %d", len(cache.entries), callerCustomerMaxEntries)
	}
	if _, ok := cache.get("extra"); !ok {
		t.Error("the new entry must be kept")
	}
	// Once they expire, a put sweeps them all.
	now = now.Add(callerCustomerTTL + time.Second)
	cache.put("fresh", "c")
	if len(cache.entries) != 1 {
		t.Errorf("after expiry: entries = %d, want 1", len(cache.entries))
	}
	if _, ok := cache.get("fresh"); !ok {
		t.Error("fresh entry lost")
	}
	if _, ok := cache.get("gone"); ok {
		t.Error("unknown key hit")
	}
}

// Concurrent get/put (including fills past the bound, which evict) must be race free and keep the
// cache within its bound; run with -race.
func TestCallerCustomerCache_ConcurrentGetPutEvict(t *testing.T) {
	c := newCallerCustomerCache()
	var mu sync.Mutex
	now := time.Now()
	c.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }

	const workers = 8
	perWorker := callerCustomerMaxEntries/2 + 100 // together far past the bound
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				key := "w" + strconv.Itoa(w) + "-" + strconv.Itoa(i)
				c.put(key, "cust-"+key)
				if id, ok := c.get(key); ok && id != "cust-"+key {
					t.Errorf("get(%s) = %q", key, id)
				}
				c.put("shared", "cust-shared") // overwrite of an existing key under contention
				if i%200 == 0 {
					mu.Lock() // let some entries expire so the expired-first eviction runs too
					now = now.Add(callerCustomerTTL + time.Second)
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.entries); n > callerCustomerMaxEntries {
		t.Errorf("cache holds %d entries, bound is %d", n, callerCustomerMaxEntries)
	}
}
