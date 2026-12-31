package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The retention of the credit-history rows kept after an erasure (docs/architecture/PERSONAL_DATA.md
// 4.7). The period is a recommendation, not a decided value, so it is configuration:
//
//	CREDIT_RESTRICTED_RETENTION_MONTHS  months after the erasure request after which a kept row is
//	                                    deleted whatever is still owed (default 24, 1 to 120)
//	CREDIT_RETENTION_INTERVAL           how often the retention job runs (Go duration, default 1h,
//	                                    at least minRetentionInterval)
const (
	defaultRetentionMonths   = 24
	maxRetentionMonths       = 120
	defaultRetentionInterval = time.Hour
)

// minRetentionInterval is a variable so a test can run the job quickly.
var minRetentionInterval = time.Minute

type retentionConfig struct {
	months   int
	interval time.Duration
}

func readRetentionConfig(getEnv func(string) string) (retentionConfig, error) {
	cfg := retentionConfig{months: defaultRetentionMonths, interval: defaultRetentionInterval}
	if raw := strings.TrimSpace(getEnv("CREDIT_RESTRICTED_RETENTION_MONTHS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxRetentionMonths {
			return retentionConfig{}, fmt.Errorf("invalid CREDIT_RESTRICTED_RETENTION_MONTHS %q: want a whole number of months from 1 to %d", raw, maxRetentionMonths)
		}
		cfg.months = n
	}
	if raw := strings.TrimSpace(getEnv("CREDIT_RETENTION_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < minRetentionInterval {
			return retentionConfig{}, fmt.Errorf("invalid CREDIT_RETENTION_INTERVAL %q: want a Go duration of at least %s", raw, minRetentionInterval)
		}
		cfg.interval = d
	}
	return cfg, nil
}
