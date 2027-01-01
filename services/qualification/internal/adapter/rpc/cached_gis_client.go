package rpc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"

	"github.com/redis/go-redis/v9"
)

// gisCacheTTL bounds how long an answer outlives a GIS provider or GEO_UNSERVED_CITIES change.
// The footprint rarely changes and the answer is one bit, so one hour keeps the hit rate high
// while a provider switch settles quickly; the qualification service does not know which
// provider answers, so a provider tag in the key is not possible.
const gisCacheTTL = time.Hour

// gisKeyVersion is part of every key: bump it to retire all entries at once. v2 is the hashed
// scheme; the older plaintext keys (no version segment) are never read and expire on their own.
const gisKeyVersion = "v2"

// CachedGISClient decorates a GISClient with Redis caching
type CachedGISClient struct {
	next      ports.GISClient
	redis     *redis.Client
	logger    *slog.Logger
	ttl       time.Duration
	keyPrefix string
}

func NewCachedGISClient(next ports.GISClient, rdb *redis.Client, logger *slog.Logger, keyPrefix string) *CachedGISClient {
	return &CachedGISClient{
		next:      next,
		redis:     rdb,
		logger:    logger,
		ttl:       gisCacheTTL,
		keyPrefix: keyPrefix,
	}
}

// Cached values: "1" (in the footprint), "0" (outside, no reason) or "0:<REASON>" (outside, with
// the provider's reason). Entries written before the reason existed are "0" and read back
// without a reason until they expire (at most gisCacheTTL).
func (c *CachedGISClient) CheckPolygon(ctx context.Context, addr domain.Address) (domain.GISResult, error) {
	key := c.cacheKey(addr)

	// Try Cache
	val, err := c.redis.Get(ctx, key).Result()
	if err == nil {
		// Hit
		// The address is personal data: log the city only.
		c.logger.Info("GIS Cache Hit", "city", addr.City, "val", val)
		return decodeGISResult(val), nil
	}
	if err != redis.Nil {
		c.logger.Warn("Redis read failed", "error", err)
	}

	// Miss -> Call Source
	res, err := c.next.CheckPolygon(ctx, addr)
	if err != nil {
		return domain.GISResult{}, err
	}

	// Set Cache
	if err := c.redis.Set(ctx, key, encodeGISResult(res), c.ttl).Err(); err != nil {
		c.logger.Warn("Redis write failed", "error", err)
	}

	return res, nil
}

func encodeGISResult(r domain.GISResult) string {
	switch {
	case r.InFootprint:
		return "1"
	case r.Reason != "":
		return "0:" + r.Reason
	}
	return "0"
}

func decodeGISResult(v string) domain.GISResult {
	if v == "1" {
		return domain.GISResult{InFootprint: true}
	}
	reason, _ := strings.CutPrefix(v, "0:")
	if reason == v {
		reason = ""
	}
	return domain.GISResult{Reason: reason}
}

// cacheKey is the prefix plus the hex SHA-256 of the normalized address, so no personal data
// (street, house number) sits in Valkey keys or tooling output.
//
// Normalization is exactly what the geo-address provider does before it answers: every field is
// trimmed and only the city is lower-cased. The cache must never merge two addresses a provider
// answers differently, so it must not be wider than that (MockGISClient and mock-gis follow the
// same rule). Every field is length-prefixed, so no field content, control characters included,
// can move a boundary and make two different addresses hash alike.
func (c *CachedGISClient) cacheKey(addr domain.Address) string {
	h := sha256.New()
	for i, f := range []string{addr.Zip, addr.City, addr.Street, addr.Number} {
		f = strings.TrimSpace(f)
		if i == 1 {
			f = strings.ToLower(f)
		}
		h.Write([]byte(strconv.Itoa(len(f)) + ":"))
		h.Write([]byte(f))
	}
	return c.keyPrefix + "gis:polygon:" + gisKeyVersion + ":" + hex.EncodeToString(h.Sum(nil))
}
