package main

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"tmf/pkg/envconfig"
	"tmf/services/credit-check/internal/adapter/bureau/standin"
	"tmf/services/credit-check/internal/adapter/handler"
	"tmf/services/credit-check/internal/core/ports"
	"tmf/services/credit-check/internal/usecase"
)

// bureauStandIn is the CREDIT_BUREAU_PROVIDER value of the stand-in adapter
// (internal/adapter/bureau/standin).
const bureauStandIn = "standin"

// maxBureauTimeout is the largest CREDIT_BUREAU_TIMEOUT accepted: the self-service BFF's checkout
// pre-check waits creditRPCTimeout (10 s, services/self-service/bff/internal/transport/http/credit_precheck.go)
// for Credit Check's answer, so a longer bureau deadline would let the BFF give up before the
// referral for an unanswered bureau could be returned. 8 s leaves 2 s for the rest of the round trip.
const maxBureauTimeout = 8 * time.Second

// bureauConfig is the validated choice of the credit bureau adapter and the stand-in's test
// settings.
type bureauConfig struct {
	provider string
	// timeout bounds each call to the bureau.
	timeout time.Duration
	// standin holds the stand-in's test settings (unavailable subjects, a delay).
	standin standin.Options
}

// readBureauConfig validates the choice of the credit bureau adapter, so a bad choice stops the
// start before anything is opened. CREDIT_BUREAU_PROVIDER names the adapter; unset it is
// "standin", Credit Check's own history answering as the bureau (a test double, for tests and
// staging). It is the only adapter until a real provider's is written
// (docs/interfaces/external/credit-bureau.md), so any other value is refused. A production
// deployment must not run the stand-in without anyone noticing: with APP_ENV=production (or
// "prod", as the self-service BFF also reads it) the start is refused unless
// CREDIT_BUREAU_ALLOW_STANDIN=true says it is intended (a pilot scored on the platform's own
// history), and then a warning is logged.
//
// CREDIT_BUREAU_TIMEOUT (default 3s, a positive Go duration of at most 8s, so the BFF's 10 s wait
// for the checkout pre-check still gets the referral; longer is refused) bounds each call to the bureau; an
// outage or a timeout makes the order a referral, never an approval. Two settings exist for the
// stand-in's tests only, so a smoke run can drive an outage and a timeout:
// CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS (comma-separated customer ids the "bureau" cannot answer
// for) and CREDIT_BUREAU_STANDIN_SLOW_IDS (ids whose answer takes CREDIT_BUREAU_STANDIN_DELAY, a
// Go duration, default 1m). They are refused in production even when the stand-in is allowed:
// they would send real customers' orders to review.
func readBureauConfig(getEnv func(string) string) (bureauConfig, error) {
	cfg := bureauConfig{provider: strings.ToLower(strings.TrimSpace(getEnv("CREDIT_BUREAU_PROVIDER")))}
	if cfg.provider == "" {
		cfg.provider = bureauStandIn
	}
	if cfg.provider != bureauStandIn {
		return cfg, fmt.Errorf("CREDIT_BUREAU_PROVIDER %q is unknown: the only provider is %q", cfg.provider, bureauStandIn)
	}
	var err error
	if cfg.timeout, err = envconfig.PositiveDuration("CREDIT_BUREAU_TIMEOUT", strings.TrimSpace(getEnv("CREDIT_BUREAU_TIMEOUT")),
		usecase.DefaultBureauTimeout, "3s"); err != nil {
		return cfg, err
	}
	if cfg.timeout > maxBureauTimeout {
		return cfg, fmt.Errorf("CREDIT_BUREAU_TIMEOUT %q is too long: at most %s, so the checkout's 10s wait for the credit check "+
			"still receives the referral of an unanswered bureau", cfg.timeout, maxBureauTimeout)
	}
	cfg.standin.UnavailableIDs = splitIDs(getEnv("CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS"))
	cfg.standin.SlowIDs = splitIDs(getEnv("CREDIT_BUREAU_STANDIN_SLOW_IDS"))
	if v := strings.TrimSpace(getEnv("CREDIT_BUREAU_STANDIN_DELAY")); v != "" {
		if cfg.standin.Delay, err = time.ParseDuration(v); err != nil || cfg.standin.Delay < 0 {
			return cfg, fmt.Errorf("CREDIT_BUREAU_STANDIN_DELAY must be a non-negative duration such as 5s, got %q", v)
		}
	}
	if !isProduction(getEnv("APP_ENV")) {
		return cfg, nil
	}
	for _, fixture := range []struct {
		name string
		set  bool
	}{
		{"CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS", len(cfg.standin.UnavailableIDs) > 0},
		{"CREDIT_BUREAU_STANDIN_SLOW_IDS", len(cfg.standin.SlowIDs) > 0},
		{"CREDIT_BUREAU_STANDIN_DELAY", cfg.standin.Delay != 0},
	} {
		if fixture.set {
			return cfg, fmt.Errorf("%s is refused with APP_ENV=production: it is for smoke runs of the stand-in", fixture.name)
		}
	}
	allowed := false
	if v := getEnv("CREDIT_BUREAU_ALLOW_STANDIN"); v != "" {
		if allowed, err = strconv.ParseBool(v); err != nil {
			return cfg, fmt.Errorf("CREDIT_BUREAU_ALLOW_STANDIN must be true or false, got %q", v)
		}
	}
	if !allowed {
		return cfg, fmt.Errorf("CREDIT_BUREAU_PROVIDER %q is the stand-in credit bureau, a test double: refused with APP_ENV=production "+
			"(configure a real provider, or set CREDIT_BUREAU_ALLOW_STANDIN=true to run it knowingly)", cfg.provider)
	}
	slog.Warn("running the stand-in credit bureau in production: credit is scored on the platform's own history, not an agency's report", "provider", cfg.provider)
	return cfg, nil
}

// standInExemptions reads CREDIT_EXEMPT_CUSTOMER_IDS, the stand-in list of customers approved
// without scoring in every currency. The real exemptions are data an operator manages through the
// admin API (the credit_exemptions table: validity window, currency, reason, audit), so the list
// is for tests and staging, and with APP_ENV=production a non-empty one is refused outright (no
// override: a list in the environment has no window, no reason and no audit trail).
func standInExemptions(getEnv func(string) string) ([]string, error) {
	ids := splitIDs(getEnv("CREDIT_EXEMPT_CUSTOMER_IDS"))
	if len(ids) > 0 && isProduction(getEnv("APP_ENV")) {
		return nil, fmt.Errorf("CREDIT_EXEMPT_CUSTOMER_IDS is refused with APP_ENV=production: it is a stand-in for tests and staging; "+
			"grant exemptions through the admin API (POST %s)", handler.ExemptionsPath)
	}
	return ids, nil
}

// splitIDs reads a comma-separated list of customer ids; blank entries are dropped.
func splitIDs(raw string) []string {
	var ids []string
	for _, id := range strings.Split(raw, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// newBureau builds the adapter the config chose over the service's own history store.
func (c bureauConfig) newBureau(history ports.HistoryStore) ports.Bureau {
	return standin.New(history, c.standin)
}

// isProduction mirrors the self-service BFF's reading of APP_ENV (services/self-service/bff/internal/config):
// "production" and "prod", case-insensitive. Each service is a module of its own and no shared
// package holds the notion, so it is repeated here (as geo-address, account-payment and appointment do)
// rather than a module dependency added.
func isProduction(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	}
	return false
}
