// Package ratelimit holds the BFF's request rate limiting: a bounded store of
// token buckets (golang.org/x/time/rate) keyed by user or client address, the
// client-address resolution behind trusted proxies, and the env configuration.
//
// State is in memory and per replica; see services/self-service/docs/BFF_RATE_LIMITING.md.
package ratelimit

import (
	"container/list"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// minIdleTTL is the least time an idle key is kept, so a very fast refill rate
// does not turn the store into a per-request allocator.
const minIdleTTL = time.Minute

// maxIdleTTL caps how long a bucket of a very slow limit is kept idle.
const maxIdleTTL = 24 * time.Hour

// Limit is a token bucket: Rate tokens per second refill, Burst tokens deep.
type Limit struct {
	Rate  float64
	Burst int
}

// NewLimiter returns a fresh bucket for the limit (used for per-connection
// websocket message limits, which need no key store).
func NewLimiter(l Limit) *rate.Limiter { return rate.NewLimiter(rate.Limit(l.Rate), l.Burst) }

// Store keeps one token bucket per key and is safe for concurrent use. Its
// memory is bounded two ways. A bucket idle for longer than it takes to refill
// completely is equivalent to a new one, so it is dropped (the ttl, at least a
// minute). When maxKeys buckets are live the least recently used one is evicted
// too, so a flood of distinct keys cannot grow memory without bound; the cost of
// that is that an evicted key starts again with a full bucket.
type Store struct {
	limit   Limit
	maxKeys int
	ttl     time.Duration
	now     func() time.Time

	mu    sync.Mutex
	items map[string]*list.Element // key -> element of lru holding *entry
	lru   *list.List               // front = most recently used
}

type entry struct {
	key  string
	lim  *rate.Limiter
	seen time.Time
}

// NewStore returns a store enforcing limit per key with at most maxKeys live
// keys. now is the clock (time.Now in production).
func NewStore(limit Limit, maxKeys int, now func() time.Time) *Store {
	ttl := minIdleTTL
	if refill := float64(limit.Burst) / limit.Rate; refill > ttl.Seconds() {
		ttl = time.Duration(min(refill, maxIdleTTL.Seconds()) * float64(time.Second))
	}
	return &Store{limit: limit, maxKeys: maxKeys, ttl: ttl, now: now, items: map[string]*list.Element{}, lru: list.New()}
}

// Allow takes one token from key's bucket. When none is available it returns
// false and how long until one is.
func (s *Store) Allow(key string) (ok bool, retryAfter time.Duration) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(now)

	el, found := s.items[key]
	if found {
		s.lru.MoveToFront(el)
	} else {
		if len(s.items) >= s.maxKeys {
			s.remove(s.lru.Back())
		}
		el = s.lru.PushFront(&entry{key: key, lim: NewLimiter(s.limit)})
		s.items[key] = el
	}
	e := el.Value.(*entry)
	e.seen = now

	res := e.lim.ReserveN(now, 1)
	if delay := res.DelayFrom(now); delay > 0 {
		res.CancelAt(now) // a rejected request must not consume a future token
		return false, delay
	}
	return true, 0
}

// Len is the number of live keys.
func (s *Store) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

// expire drops idle keys from the cold end of the LRU list (which is ordered by
// last use, so it stops at the first live one).
func (s *Store) expire(now time.Time) {
	for el := s.lru.Back(); el != nil; el = s.lru.Back() {
		if now.Sub(el.Value.(*entry).seen) <= s.ttl {
			return
		}
		s.remove(el)
	}
}

func (s *Store) remove(el *list.Element) {
	delete(s.items, el.Value.(*entry).key)
	s.lru.Remove(el)
}
