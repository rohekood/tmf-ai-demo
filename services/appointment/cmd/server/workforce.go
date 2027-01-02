package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"tmf/pkg/envconfig"
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

// wfmStandIn is the APPOINTMENT_WFM_PROVIDER value of the stand-in adapter (internal/adapter/workforce/standin).
const wfmStandIn = "standin"

// workforceAdapter builds the field workforce adapter of one provider over the service's own
// repository. localCrew says the crew is this service's own table (only the stand-in's is), so
// the technician admin API may write it; for any other provider the workforce system owns the
// crew and that API answers 501 notSupported (usecase.WithLocalCrew is not passed).
type workforceAdapter func(repo *repository.Repo) (adapter ports.Workforce, localCrew bool)

// providerTable maps the providers APPOINTMENT_WFM_PROVIDER may name to their adapter builders.
type providerTable map[string]workforceAdapter

// defaultProviders is the table of the running service: the stand-in until a real provider's
// adapter is written (docs/interfaces/external/wfm.md), which is added here. A fresh table per
// call and passed explicitly (run, readWorkforceConfig), so a test can add a provider that is not
// the stand-in without touching global state.
func defaultProviders() providerTable {
	return providerTable{
		wfmStandIn: func(repo *repository.Repo) (ports.Workforce, bool) { return standin.New(repo), true },
	}
}

// workforceOptions returns the use case options that follow from the chosen adapter: the local
// crew only for the stand-in.
func workforceOptions(localCrew bool, timeout time.Duration) []usecase.Option {
	opts := []usecase.Option{usecase.WithWorkforceTimeout(timeout)}
	if localCrew {
		opts = append(opts, usecase.WithLocalCrew())
	}
	return opts
}

// knownProviders lists the registered provider names, sorted, for the refusal message.
func (p providerTable) known() string {
	names := make([]string, 0, len(p))
	for n := range p {
		names = append(names, fmt.Sprintf("%q", n))
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// workforceConfig is the validated choice of the field workforce adapter and the stand-in's
// test settings.
type workforceConfig struct {
	provider string
	// seedCrew loads standin.DefaultCrew when the crew is empty.
	seedCrew bool
	// clockOffset is added to the clock of the use case (zero: the real one).
	clockOffset time.Duration
	// timeout bounds each call to the workforce system made inside a transaction.
	timeout time.Duration
}

// readWorkforceConfig validates the choice of the field workforce (WFM) adapter, so a bad choice
// stops the start before anything is opened. APPOINTMENT_WFM_PROVIDER names the adapter; unset it
// is "standin", the service's own technician tables answering as the WFM (a test double, for tests
// and staging). It is the only adapter until a real provider's is written
// (docs/interfaces/external/wfm.md), so any other value is refused. A production deployment must
// not run the stand-in without anyone noticing: with APP_ENV=production (or "prod", as the
// self-service BFF also reads it) the start is refused unless APPOINTMENT_WFM_ALLOW_STANDIN=true
// says it is intended (a pilot on the crew table), and then a warning is logged.
//
// Two settings exist for the stand-in's tests only: APPOINTMENT_STANDIN_SEED_CREW=true loads the
// fixture crew into an empty crew table, and APPOINTMENT_STANDIN_CLOCK_OFFSET (a Go duration such
// as 72h) moves the service's clock forward, so a smoke run can reach the start of a slot that
// lies days ahead. The offset is refused in production even when the stand-in is allowed: a
// shifted clock would book and complete visits at the wrong time. The seed is refused in
// production for the same reason (fixture technicians must not take real visits).
// APPOINTMENT_WFM_TIMEOUT (default 5s, a positive Go duration, under the consumer's message timeout
// less a second) bounds each call to the workforce system made inside a transaction; the erase's
// time for one more cancel is derived from it (usecase.CancelMargin).
func readWorkforceConfig(getEnv func(string) string, providers providerTable) (workforceConfig, error) {
	cfg := workforceConfig{provider: strings.ToLower(strings.TrimSpace(getEnv("APPOINTMENT_WFM_PROVIDER")))}
	if cfg.provider == "" {
		cfg.provider = wfmStandIn
	}
	if _, ok := providers[cfg.provider]; !ok {
		return cfg, fmt.Errorf("APPOINTMENT_WFM_PROVIDER %q is unknown: the providers are %s", cfg.provider, providers.known())
	}
	var err error
	if cfg.timeout, err = envconfig.PositiveDuration("APPOINTMENT_WFM_TIMEOUT", strings.TrimSpace(getEnv("APPOINTMENT_WFM_TIMEOUT")),
		usecase.DefaultWorkforceTimeout, "5s"); err != nil {
		return cfg, err
	}
	// A cancel of the erase (workforce call and transaction) must fit in one delivery, or phase 1 of
	// the erase of a customer with a live visit could never finish.
	if m := usecase.CancelMargin(cfg.timeout); m >= messageTimeout {
		return cfg, fmt.Errorf("APPOINTMENT_WFM_TIMEOUT %s is too long: with the transaction (%s) it must stay under the consumer's message timeout %s, or the erase of a customer's visits cannot finish",
			cfg.timeout, m, messageTimeout)
	}
	if cfg.seedCrew, err = envBool(getEnv, "APPOINTMENT_STANDIN_SEED_CREW"); err != nil {
		return cfg, err
	}
	if v := strings.TrimSpace(getEnv("APPOINTMENT_STANDIN_CLOCK_OFFSET")); v != "" {
		if cfg.clockOffset, err = time.ParseDuration(v); err != nil || cfg.clockOffset < 0 {
			return cfg, fmt.Errorf("APPOINTMENT_STANDIN_CLOCK_OFFSET must be a non-negative duration such as 72h, got %q", v)
		}
	}
	if cfg.provider != wfmStandIn {
		// The fixture crew and the moved clock belong to the stand-in: a real system owns its crew.
		if cfg.seedCrew || cfg.clockOffset != 0 {
			return cfg, fmt.Errorf("APPOINTMENT_STANDIN_SEED_CREW and APPOINTMENT_STANDIN_CLOCK_OFFSET are for the stand-in only, not for provider %q", cfg.provider)
		}
		return cfg, nil
	}
	if !isProduction(getEnv("APP_ENV")) {
		return cfg, nil
	}
	if cfg.clockOffset != 0 {
		return cfg, errors.New("APPOINTMENT_STANDIN_CLOCK_OFFSET is refused with APP_ENV=production: it is for smoke runs of the stand-in")
	}
	if cfg.seedCrew {
		return cfg, errors.New("APPOINTMENT_STANDIN_SEED_CREW is refused with APP_ENV=production: it loads the fixture technicians TECH-001 and TECH-002, which are for tests and staging")
	}
	allowed, err := envBool(getEnv, "APPOINTMENT_WFM_ALLOW_STANDIN")
	if err != nil {
		return cfg, err
	}
	if !allowed {
		return cfg, fmt.Errorf("APPOINTMENT_WFM_PROVIDER %q is the stand-in field workforce system, a test double: refused with APP_ENV=production "+
			"(configure a real provider, or set APPOINTMENT_WFM_ALLOW_STANDIN=true to run it knowingly)", cfg.provider)
	}
	slog.Warn("running the stand-in field workforce system in production: technicians come from the service's own table, not a WFM", "provider", cfg.provider)
	return cfg, nil
}

// envBool reads a boolean setting; unset or empty is false.
func envBool(getEnv func(string) string, name string) (bool, error) {
	v := getEnv(name)
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", name, v)
	}
	return b, nil
}

// isProduction mirrors the self-service BFF's reading of APP_ENV (services/self-service/bff/internal/config):
// "production" and "prod", case-insensitive. Each service is a module of its own and no shared
// package holds the notion, so it is repeated here rather than a module dependency added.
func isProduction(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	}
	return false
}

// seedCrew loads the stand-in's fixture crew when there is no technician at all: a database that
// already has a crew (the migrations used to seed one, an operator may have edited it) is left as
// it is.
func seedCrew(ctx context.Context, uc ports.Scheduling) error {
	existing, err := uc.ListTechnicians(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the crew: %w", err)
	}
	if len(existing) > 0 {
		return nil
	}
	for _, t := range standin.DefaultCrew() {
		if _, err := uc.CreateTechnician(ctx, t); err != nil && !errors.Is(err, domain.ErrAlreadyExists) {
			return fmt.Errorf("failed to seed technician %s: %w", t.ID, err)
		}
	}
	slog.Info("seeded the stand-in crew", "technicians", len(standin.DefaultCrew()))
	return nil
}
