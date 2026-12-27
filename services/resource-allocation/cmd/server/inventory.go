package main

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"tmf/pkg/envconfig"
	"tmf/services/resource-allocation/internal/usecase"
)

// inventoryStandIn is the RESOURCE_INVENTORY_PROVIDER value of the stand-in adapter
// (internal/adapter/inventory/standin).
const inventoryStandIn = "standin"

// inventoryConfig is the validated choice of the network inventory adapter and its settings.
type inventoryConfig struct {
	provider string
	// seedPools loads standin.DefaultPools when the stock is empty.
	seedPools bool
	// timeout is the deadline of each call to the inventory.
	timeout time.Duration
}

// readInventoryConfig validates the choice of the network inventory adapter, so a bad choice
// stops the start before anything is opened. RESOURCE_INVENTORY_PROVIDER names the adapter; unset
// it is "standin", the service's own pool tables answering as the inventory (a test double, for
// tests and staging). It is the only adapter until a real provider's is written
// (docs/interfaces/external/network-inventory.md), so any other value is refused. A production
// deployment must not run the stand-in without anyone noticing: with APP_ENV=production (or
// "prod", as the self-service BFF also reads it) the start is refused unless
// RESOURCE_INVENTORY_ALLOW_STANDIN=true says it is intended (a pilot on a hand-kept stock), and
// then a warning is logged.
//
// RESOURCE_STANDIN_SEED_POOLS=true loads the fixture stock (8 ports, 8 VLAN ids, 8 ONTs) into an
// empty stock, for tests and staging; the migrations seed none. RESOURCE_INVENTORY_TIMEOUT is the
// deadline of each call to the inventory (a Go duration, default 10s). The seed is refused with
// APP_ENV=production even when RESOURCE_INVENTORY_ALLOW_STANDIN=true: fixture ports and ONTs must
// not become an operator's stock (the same rule as the appointment service's crew seed). A
// database that ran the former migration 000001 already holds those rows; see section 12 of the
// service's ARCHITECTURE.md for what an operator does.
func readInventoryConfig(getEnv func(string) string) (inventoryConfig, error) {
	cfg := inventoryConfig{provider: strings.ToLower(strings.TrimSpace(getEnv("RESOURCE_INVENTORY_PROVIDER")))}
	if cfg.provider == "" {
		cfg.provider = inventoryStandIn
	}
	if cfg.provider != inventoryStandIn {
		return cfg, fmt.Errorf("RESOURCE_INVENTORY_PROVIDER %q is unknown: the only provider is %q", cfg.provider, inventoryStandIn)
	}
	var err error
	if cfg.seedPools, err = envBool(getEnv, "RESOURCE_STANDIN_SEED_POOLS"); err != nil {
		return cfg, err
	}
	if cfg.timeout, err = envconfig.PositiveDuration("RESOURCE_INVENTORY_TIMEOUT", getEnv("RESOURCE_INVENTORY_TIMEOUT"), usecase.DefaultInventoryTimeout, "10s"); err != nil {
		return cfg, err
	}
	if !isProduction(getEnv("APP_ENV")) {
		return cfg, nil
	}
	if cfg.seedPools {
		return cfg, errors.New("RESOURCE_STANDIN_SEED_POOLS is refused with APP_ENV=production: it loads the fixture ports, VLAN ids and ONTs, which are for tests and staging")
	}
	allowed, err := envBool(getEnv, "RESOURCE_INVENTORY_ALLOW_STANDIN")
	if err != nil {
		return cfg, err
	}
	if !allowed {
		return cfg, fmt.Errorf("RESOURCE_INVENTORY_PROVIDER %q is the stand-in network inventory, a test double: refused with APP_ENV=production "+
			"(configure a real provider, or set RESOURCE_INVENTORY_ALLOW_STANDIN=true to run it knowingly)", cfg.provider)
	}
	slog.Warn("running the stand-in network inventory in production: the pools are the service's own table, not the inventory of record", "provider", cfg.provider)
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
