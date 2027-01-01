package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tmf/services/recommendation/internal/adapter/ranker"
	"tmf/services/recommendation/internal/core/ports"
	"tmf/services/recommendation/internal/usecase"
)

// Ranker providers (RECOMMENDATION_RANKER). The rule order is the default.
const (
	rankerRule = "rule"
	rankerMock = "mock"
	rankerHTTP = "http"

	defaultRankerTimeout = "2s"
)

// rankerConfig is the ranking choice read from the environment.
type rankerConfig struct {
	ranker  ports.Ranker // nil: the rule order, no re-ranking
	timeout time.Duration
}

// rankerFromEnv reads the ranking configuration: RECOMMENDATION_RANKER (rule, the default; mock;
// http), RECOMMENDATION_RANKER_URL and RECOMMENDATION_RANKER_API_KEY (the provider's https URL and
// its key, the key from a secret and never a default; both for http only) and
// RECOMMENDATION_RANKER_TIMEOUT (a positive Go duration, default 2s; the rule order is used when
// the provider is slower). The mock is a test double: with APP_ENV=production it is refused
// unless RECOMMENDATION_RANKER_ALLOW_MOCK=true.
func rankerFromEnv(getEnv func(string) string) (rankerConfig, error) {
	timeout, err := time.ParseDuration(orDefault(getEnv("RECOMMENDATION_RANKER_TIMEOUT"), defaultRankerTimeout))
	if err != nil || timeout <= 0 {
		return rankerConfig{}, fmt.Errorf("invalid RECOMMENDATION_RANKER_TIMEOUT %q: want a positive duration such as 2s", getEnv("RECOMMENDATION_RANKER_TIMEOUT"))
	}
	cfg := rankerConfig{timeout: timeout}
	switch provider := strings.ToLower(strings.TrimSpace(orDefault(getEnv("RECOMMENDATION_RANKER"), rankerRule))); provider {
	case rankerRule:
	case rankerMock:
		if isProduction(getEnv("APP_ENV")) && getEnv("RECOMMENDATION_RANKER_ALLOW_MOCK") != "true" {
			return cfg, fmt.Errorf("RECOMMENDATION_RANKER=mock is a test double: refused with APP_ENV=production unless RECOMMENDATION_RANKER_ALLOW_MOCK=true")
		}
		cfg.ranker = ranker.Mock{}
	case rankerHTTP:
		u, err := url.Parse(getEnv("RECOMMENDATION_RANKER_URL"))
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return cfg, fmt.Errorf("RECOMMENDATION_RANKER=http needs RECOMMENDATION_RANKER_URL, an http(s) URL")
		}
		if u.Scheme != "https" && isProduction(getEnv("APP_ENV")) {
			return cfg, fmt.Errorf("RECOMMENDATION_RANKER_URL must be https with APP_ENV=production")
		}
		cfg.ranker = ranker.NewHTTP(u.String(), getEnv("RECOMMENDATION_RANKER_API_KEY"), &http.Client{Timeout: timeout})
	default:
		return cfg, fmt.Errorf("invalid RECOMMENDATION_RANKER %q: want rule, mock or http", provider)
	}
	return cfg, nil
}

// isProduction reads APP_ENV as the other services do: "production" and "prod", case-insensitive.
func isProduction(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	}
	return false
}

// rankerOptions is the use-case option for the configured ranker: none for the rule order.
func rankerOptions(c rankerConfig) []usecase.Option {
	if c.ranker == nil {
		return nil
	}
	return []usecase.Option{usecase.WithRanker(c.ranker, c.timeout)}
}
