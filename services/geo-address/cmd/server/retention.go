package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"tmf/services/geo-address/internal/core/domain"
)

// The retention of the address register (docs/ARCHITECTURE.md, "Retention of the register"). The
// period is a recommendation, not a decided business value, so it is configuration:
//
//	GEO_ADDRESS_RETENTION_DAYS   days an address is kept after it was last validated or read
//	                             (default 365, 7 to 3650)
//	GEO_ADDRESS_PRUNE_INTERVAL   how often the retention job runs (Go duration, default 1h, at
//	                             least minPruneInterval)
const (
	defaultPruneInterval = time.Hour
	day                  = 24 * time.Hour
)

// minPruneInterval is a variable so a test can run the job quickly.
var minPruneInterval = time.Minute

type retentionConfig struct {
	period   time.Duration
	interval time.Duration
}

func readRetentionConfig(getEnv func(string) string) (retentionConfig, error) {
	cfg := retentionConfig{period: domain.RetentionDefault, interval: defaultPruneInterval}
	if raw := strings.TrimSpace(getEnv("GEO_ADDRESS_RETENTION_DAYS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || time.Duration(n)*day < domain.RetentionMin || time.Duration(n)*day > domain.RetentionMax {
			return retentionConfig{}, fmt.Errorf("invalid GEO_ADDRESS_RETENTION_DAYS %q: want a whole number of days from %d to %d",
				raw, domain.RetentionMin/day, domain.RetentionMax/day)
		}
		cfg.period = time.Duration(n) * day
	}
	if raw := strings.TrimSpace(getEnv("GEO_ADDRESS_PRUNE_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < minPruneInterval {
			return retentionConfig{}, fmt.Errorf("invalid GEO_ADDRESS_PRUNE_INTERVAL %q: want a Go duration of at least %s", raw, minPruneInterval)
		}
		cfg.interval = d
	}
	return cfg, nil
}
