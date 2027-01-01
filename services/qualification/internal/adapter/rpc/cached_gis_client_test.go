package rpc

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"tmf/services/qualification/internal/core/domain"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type mockNextGIS struct {
	called int
	result domain.GISResult
	err    error
}

func (m *mockNextGIS) CheckPolygon(ctx context.Context, addr domain.Address) (domain.GISResult, error) {
	m.called++
	return m.result, m.err
}

// The cache key holds the street and number (personal data): a cache hit must not log it.
func TestCachedGISClient_HitLogsNoStreetOrNumber(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	var logs bytes.Buffer
	c := NewCachedGISClient(&mockNextGIS{result: domain.GISResult{InFootprint: true}}, rdb, slog.New(slog.NewTextHandler(&logs, nil)), "qualification:")
	addr := domain.Address{Zip: "10115", City: "Berlin", Street: "Confidential Allee", Number: "7741"}

	for i := 0; i < 2; i++ { // miss, then hit
		if _, err := c.CheckPolygon(context.Background(), addr); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if !strings.Contains(logs.String(), "GIS Cache Hit") || !strings.Contains(logs.String(), "Berlin") {
		t.Fatalf("expected the hit to be logged with the city, got %q", logs.String())
	}
	for _, leak := range []string{"Confidential", "7741"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("log leaks %q: %s", leak, logs.String())
		}
	}
}

// The key must not hold personal data: street and number never appear in a Valkey key, the key
// keeps the prefix, and spelling variants of one address share an entry.
func TestCachedGISClient_KeyIsHashedNormalizedAddress(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mock := &mockNextGIS{result: domain.GISResult{InFootprint: true}}
	c := NewCachedGISClient(mock, rdb, slog.New(slog.NewTextHandler(io.Discard, nil)), "qualification:")
	ctx := context.Background()

	a := domain.Address{Zip: "10115", City: "Berlin", Street: "Confidential Allee", Number: "7741"}
	b := domain.Address{Zip: " 10115", City: "BERLIN ", Street: "Confidential Allee ", Number: "7741 "}
	for _, addr := range []domain.Address{a, b} {
		if _, err := c.CheckPolygon(ctx, addr); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if mock.called != 1 {
		t.Errorf("spelling variants must share one entry, source called %d times", mock.called)
	}
	keys := mr.Keys()
	if len(keys) != 1 {
		t.Fatalf("expected one key, got %v", keys)
	}
	hashed := regexp.MustCompile(`^qualification:gis:polygon:v2:[0-9a-f]{64}$`)
	if !hashed.MatchString(keys[0]) {
		t.Errorf("key %q is not prefix + hex SHA-256", keys[0])
	}
	for _, leak := range []string{"Confidential", "confidential", "7741", "Berlin", "berlin", "10115"} {
		if strings.Contains(keys[0], leak) {
			t.Errorf("key leaks %q: %s", leak, keys[0])
		}
	}
	if ttl := mr.TTL(keys[0]); ttl != gisCacheTTL {
		t.Errorf("ttl = %v, want %v", ttl, gisCacheTTL)
	}

	// Different addresses (also ones whose fields only differ by where the boundary falls) differ.
	for _, other := range []domain.Address{
		{Zip: "10115", City: "Berlin", Street: "Confidential Allee", Number: "7742"},
		{Zip: "10115", City: "Berlin", Street: "Confidential Alle", Number: "e7741"},
		// Street case and inner whitespace are not normalized by geo-address, so not by the cache.
		{Zip: "10115", City: "Berlin", Street: "confidential allee", Number: "7741"},
		{Zip: "10115", City: "Berlin", Street: "Confidential  Allee", Number: "7741"},
	} {
		if _, err := c.CheckPolygon(ctx, other); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if len(mr.Keys()) != 5 {
		t.Errorf("expected 5 distinct keys, got %v", mr.Keys())
	}
}

// Fields are length-prefixed: a 0x1f (or any other) character inside a field can not move a
// field boundary, so these pairs, which collided under a separator-joined scheme, stay apart.
func TestCachedGISClient_KeyFieldBoundaries(t *testing.T) {
	c := NewCachedGISClient(&mockNextGIS{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), "p:")
	pairs := [][2]domain.Address{
		{
			{Zip: "x\x1fy", City: "z", Street: "w", Number: "v"},
			{Zip: "x", City: "y", Street: "z", Number: "w\x1fv"},
		},
		{
			{Zip: "1", City: "2:3", Street: "", Number: ""},
			{Zip: "1:2", City: "3", Street: "", Number: ""},
		},
		{
			{Zip: "a", City: "bc"},
			{Zip: "ab", City: "c"},
		},
	}
	for _, p := range pairs {
		if c.cacheKey(p[0]) == c.cacheKey(p[1]) {
			t.Errorf("addresses %+v and %+v share a key", p[0], p[1])
		}
	}
}

// The mock provider and the cache agree: spellings the cache merges (city case, surrounding
// whitespace) get the same answer, and nothing else is merged.
func TestCachedGISClient_KeyMergesOnlyWhatProviderMerges(t *testing.T) {
	c := NewCachedGISClient(&mockNextGIS{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), "p:")
	m := NewMockGISClient()
	ctx := context.Background()
	variants := []domain.Address{
		{City: "Berlin"}, {City: "berlin"}, {City: " BERLIN "}, {City: "Berlin", Street: "A"}, {City: "Bern"},
	}
	for _, a := range variants {
		for _, b := range variants {
			if c.cacheKey(a) != c.cacheKey(b) {
				continue
			}
			ra, _ := m.CheckPolygon(ctx, a)
			rb, _ := m.CheckPolygon(ctx, b)
			if ra.InFootprint != rb.InFootprint {
				t.Errorf("cache merges %+v and %+v but the provider answers differently", a, b)
			}
		}
	}
}

func TestCachedGISClient_CheckPolygon(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()

	rdb := redis.NewClient(&redis.Options{
		Addr: mr.Addr(),
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mock := &mockNextGIS{result: domain.GISResult{InFootprint: true}}

	cachedClient := NewCachedGISClient(mock, rdb, logger, "qualification:")
	cachedClient.ttl = 1 * time.Hour

	ctx := context.Background()
	addr := domain.Address{Zip: "1000", City: "Berlin", Street: "Main", Number: "1"}

	exists, err := cachedClient.CheckPolygon(ctx, addr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists.InFootprint {
		t.Error("expected exists=true")
	}
	if mock.called != 1 {
		t.Errorf("expected source called 1 time, got %d", mock.called)
	}

	exists, err = cachedClient.CheckPolygon(ctx, addr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists.InFootprint {
		t.Error("expected exists=true")
	}
	if mock.called != 1 {
		t.Errorf("expected source called 1 time (cached), got %d", mock.called)
	}

	mr.SetError("redis failure")
	exists, err = cachedClient.CheckPolygon(ctx, addr)
	if err != nil {
		t.Fatalf("unexpected error during fallback: %v", err)
	}
	if !exists.InFootprint {
		t.Error("expected exists=true")
	}
	if mock.called != 2 {
		t.Errorf("expected source called 2 times (fallback), got %d", mock.called)
	}

	mr.SetError("")

	mock.err = context.DeadlineExceeded
	addrError := domain.Address{Zip: "error"}
	_, err = cachedClient.CheckPolygon(ctx, addrError)
	if err != context.DeadlineExceeded {
		t.Errorf("expected deadline exceeded, got %v", err)
	}
	mock.err = nil

	addrFalse := domain.Address{Zip: "false"}
	mock.result = domain.GISResult{}
	exists, err = cachedClient.CheckPolygon(ctx, addrFalse)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists.InFootprint {
		t.Error("expected exists=false")
	}
}

// The provider's reason survives the cache, for a miss and for a hit; an entry written before
// the reason existed ("0") reads back without one.
func TestCachedGISClient_KeepsReason(t *testing.T) {
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("failed to start miniredis: %v", err)
	}
	defer mr.Close()
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	next := &mockNextGIS{result: domain.GISResult{Reason: domain.GISReasonInvalidAddress}}
	c := NewCachedGISClient(next, rdb, slog.New(slog.NewTextHandler(io.Discard, nil)), "qualification:")
	ctx := context.Background()
	addr := domain.Address{City: "Nowhere", Street: "X"}

	for i := 0; i < 2; i++ {
		got, err := c.CheckPolygon(ctx, addr)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.InFootprint || got.Reason != domain.GISReasonInvalidAddress {
			t.Errorf("call %d: got %+v, want outside footprint with INVALID_ADDRESS", i, got)
		}
	}
	if next.called != 1 {
		t.Errorf("source called %d times, want 1 (second answer from the cache)", next.called)
	}

	require.NoError(t, mr.Set(c.cacheKey(addr), "0"))
	got, _ := c.CheckPolygon(ctx, addr)
	if got != (domain.GISResult{}) {
		t.Errorf("legacy entry read as %+v, want outside footprint without reason", got)
	}
	require.NoError(t, mr.Set(c.cacheKey(addr), "1"))
	got, _ = c.CheckPolygon(ctx, addr)
	if got != (domain.GISResult{InFootprint: true}) {
		t.Errorf("entry 1 read as %+v, want in footprint", got)
	}
}
