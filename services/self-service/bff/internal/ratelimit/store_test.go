package ratelimit

import (
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func TestStoreBurstThenRejectWithRetryAfter(t *testing.T) {
	c := newClock()
	s := NewStore(Limit{Rate: 1, Burst: 3}, 10, c.now)
	for i := 0; i < 3; i++ {
		if ok, _ := s.Allow("a"); !ok {
			t.Fatalf("request %d within the burst rejected", i)
		}
	}
	ok, retry := s.Allow("a")
	if ok {
		t.Fatal("request over the burst allowed")
	}
	if retry != time.Second {
		t.Fatalf("retry = %v, want 1s", retry)
	}
	// rejections do not borrow from the future: the wait stays 1s
	if _, retry = s.Allow("a"); retry != time.Second {
		t.Fatalf("retry after a second rejection = %v, want 1s", retry)
	}
	c.advance(time.Second)
	if ok, _ := s.Allow("a"); !ok {
		t.Fatal("token not refilled after the retry delay")
	}
}

func TestStoreKeysAreIndependent(t *testing.T) {
	s := NewStore(Limit{Rate: 1, Burst: 1}, 10, newClock().now)
	if ok, _ := s.Allow("a"); !ok {
		t.Fatal("a rejected")
	}
	if ok, _ := s.Allow("b"); !ok {
		t.Fatal("b limited by a's traffic")
	}
	if ok, _ := s.Allow("a"); ok {
		t.Fatal("a not limited")
	}
}

func TestStoreDropsIdleKeys(t *testing.T) {
	c := newClock()
	s := NewStore(Limit{Rate: 1, Burst: 1}, 10, c.now)
	s.Allow("a")
	s.Allow("b")
	c.advance(minIdleTTL + time.Second)
	s.Allow("c") // expiry runs on use
	if s.Len() != 1 {
		t.Fatalf("Len = %d, want 1 (a and b idle past the ttl)", s.Len())
	}
}

func TestStoreKeepsRecentlyUsedKeys(t *testing.T) {
	c := newClock()
	s := NewStore(Limit{Rate: 1, Burst: 1}, 10, c.now)
	s.Allow("a")
	c.advance(minIdleTTL / 2)
	s.Allow("b")
	c.advance(minIdleTTL/2 + time.Second) // a idle too long, b not
	s.Allow("c")
	if s.Len() != 2 {
		t.Fatalf("Len = %d, want 2", s.Len())
	}
}

func TestStoreEvictsLeastRecentlyUsedAtCapacity(t *testing.T) {
	c := newClock()
	s := NewStore(Limit{Rate: 0.001, Burst: 1}, 2, c.now)
	s.Allow("a")
	s.Allow("b")
	s.Allow("a") // a is now the most recently used
	s.Allow("c") // evicts b
	if s.Len() != 2 {
		t.Fatalf("Len = %d, want 2", s.Len())
	}
	if ok, _ := s.Allow("a"); ok {
		t.Fatal("a was evicted but is the most recently used")
	}
	if ok, _ := s.Allow("b"); !ok {
		t.Fatal("b should have been evicted and start with a full bucket")
	}
}

func TestStoreMemoryBoundedUnderKeyFlood(t *testing.T) {
	s := NewStore(Limit{Rate: 1, Burst: 1}, 100, newClock().now)
	for i := 0; i < 10000; i++ {
		s.Allow(string(rune('a'+i%26)) + string(rune(i)))
	}
	if s.Len() > 100 {
		t.Fatalf("Len = %d exceeds maxKeys 100", s.Len())
	}
}

func TestStoreIdleTTLFollowsRefillTime(t *testing.T) {
	if got := NewStore(Limit{Rate: 1, Burst: 1}, 1, time.Now).ttl; got != minIdleTTL {
		t.Fatalf("fast refill ttl = %v, want the minimum %v", got, minIdleTTL)
	}
	if got := NewStore(Limit{Rate: 0.01, Burst: 10}, 1, time.Now).ttl; got != 1000*time.Second {
		t.Fatalf("slow refill ttl = %v, want 1000s", got)
	}
	if got := NewStore(Limit{Rate: 1e-12, Burst: 10}, 1, time.Now).ttl; got != maxIdleTTL {
		t.Fatalf("very slow refill ttl = %v, want the cap %v", got, maxIdleTTL)
	}
}

func TestStoreConcurrent(t *testing.T) {
	s := NewStore(Limit{Rate: 1000, Burst: 1000}, 50, time.Now)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				s.Allow(string(rune('a' + i%80)))
			}
		}()
	}
	wg.Wait()
	if s.Len() > 50 {
		t.Fatalf("Len = %d exceeds maxKeys", s.Len())
	}
}

func TestStoreKeepsKeyIdleExactlyTheTTL(t *testing.T) {
	c := newClock()
	s := NewStore(Limit{Rate: 1, Burst: 1}, 10, c.now)
	s.Allow("a")
	c.advance(minIdleTTL)
	s.Allow("b")
	if s.Len() != 2 {
		t.Fatalf("Len = %d, want 2: a is idle exactly the ttl, not past it", s.Len())
	}
}
