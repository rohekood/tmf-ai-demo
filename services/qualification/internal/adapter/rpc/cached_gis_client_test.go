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
)

type mockNextGIS struct {
	called int
	result bool
	err    error
}

func (m *mockNextGIS) CheckPolygon(ctx context.Context, addr domain.Address) (bool, error) {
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
	c := NewCachedGISClient(&mockNextGIS{result: true}, rdb, slog.New(slog.NewTextHandler(&logs, nil)), "qualification:")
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
	mock := &mockNextGIS{result: true}
	c := NewCachedGISClient(mock, rdb, slog.New(slog.NewTextHandler(io.Discard, nil)), "qualification:")
	ctx := context.Background()

	a := domain.Address{Zip: "10115", City: "Berlin", Street: "Confidential Allee", Number: "7741"}
	b := domain.Address{Zip: " 10115", City: "BERLIN ", Street: "confidential   allee", Number: "7741 "}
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
	} {
		if _, err := c.CheckPolygon(ctx, other); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if len(mr.Keys()) != 3 {
		t.Errorf("expected 3 distinct keys, got %v", mr.Keys())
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
	mock := &mockNextGIS{result: true}

	cachedClient := NewCachedGISClient(mock, rdb, logger, "qualification:")
	cachedClient.ttl = 1 * time.Hour

	ctx := context.Background()
	addr := domain.Address{Zip: "1000", City: "Berlin", Street: "Main", Number: "1"}

	exists, err := cachedClient.CheckPolygon(ctx, addr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Error("expected exists=true")
	}
	if mock.called != 1 {
		t.Errorf("expected source called 1 time, got %d", mock.called)
	}

	exists, err = cachedClient.CheckPolygon(ctx, addr)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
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
	if !exists {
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
	mock.result = false
	exists, err = cachedClient.CheckPolygon(ctx, addrFalse)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists {
		t.Error("expected exists=false")
	}
}
