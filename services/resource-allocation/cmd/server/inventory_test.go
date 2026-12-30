package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	prabbit "tmf/pkg/rabbitmq"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestReadInventoryConfig_DefaultsToTheStandIn(t *testing.T) {
	cfg, err := readInventoryConfig(env(nil))

	require.NoError(t, err)
	assert.Equal(t, inventoryConfig{provider: "standin", timeout: 10 * time.Second}, cfg)

	cfg, err = readInventoryConfig(env(map[string]string{"RESOURCE_INVENTORY_PROVIDER": " StandIn ", "RESOURCE_STANDIN_SEED_POOLS": "true", "RESOURCE_INVENTORY_TIMEOUT": "3s"}))
	require.NoError(t, err)
	assert.Equal(t, inventoryConfig{provider: "standin", seedPools: true, timeout: 3 * time.Second}, cfg)
}

func TestReadInventoryConfig_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"an unknown provider": {map[string]string{"RESOURCE_INVENTORY_PROVIDER": "netcracker"},
			`RESOURCE_INVENTORY_PROVIDER "netcracker" is unknown: the only provider is "standin"`},
		"a seed flag that is no boolean": {map[string]string{"RESOURCE_STANDIN_SEED_POOLS": "yes please"},
			`RESOURCE_STANDIN_SEED_POOLS must be true or false, got "yes please"`},
		"a timeout that is no duration": {map[string]string{"RESOURCE_INVENTORY_TIMEOUT": "soon"}, "RESOURCE_INVENTORY_TIMEOUT"},
		"a timeout of zero":             {map[string]string{"RESOURCE_INVENTORY_TIMEOUT": "0s"}, "RESOURCE_INVENTORY_TIMEOUT"},
		"the stand-in in production": {map[string]string{"APP_ENV": "production"},
			"the stand-in network inventory, a test double: refused with APP_ENV=production"},
		"the stand-in in prod, any case":     {map[string]string{"APP_ENV": " Prod "}, "refused with APP_ENV=production"},
		"production with the override unset": {map[string]string{"APP_ENV": "production", "RESOURCE_INVENTORY_ALLOW_STANDIN": ""}, "RESOURCE_INVENTORY_ALLOW_STANDIN=true"},
		"production with the override false": {map[string]string{"APP_ENV": "production", "RESOURCE_INVENTORY_ALLOW_STANDIN": "false"}, "refused"},
		"the seed in production":             {map[string]string{"APP_ENV": "production", "RESOURCE_STANDIN_SEED_POOLS": "true"}, "RESOURCE_STANDIN_SEED_POOLS is refused with APP_ENV=production"},
		"the seed in prod, even when the stand-in is allowed": {map[string]string{"APP_ENV": "prod", "RESOURCE_INVENTORY_ALLOW_STANDIN": "true", "RESOURCE_STANDIN_SEED_POOLS": "true"},
			"RESOURCE_STANDIN_SEED_POOLS is refused with APP_ENV=production"},
		"production with a bad override": {map[string]string{"APP_ENV": "production", "RESOURCE_INVENTORY_ALLOW_STANDIN": "maybe"},
			`RESOURCE_INVENTORY_ALLOW_STANDIN must be true or false, got "maybe"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readInventoryConfig(env(tc.env))

			require.Error(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestReadInventoryConfig_ProductionRunsTheStandInOnlyWhenAllowedAndWarns(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)

	cfg, err := readInventoryConfig(env(map[string]string{"APP_ENV": "production", "RESOURCE_INVENTORY_ALLOW_STANDIN": "true"}))

	require.NoError(t, err)
	assert.Equal(t, "standin", cfg.provider)
	assert.Contains(t, buf.String(), "running the stand-in network inventory in production")
	assert.Contains(t, buf.String(), `"level":"WARN"`)

	buf.Reset()
	_, err = readInventoryConfig(env(map[string]string{"APP_ENV": "staging"}))
	require.NoError(t, err)
	assert.Empty(t, buf.String(), "no warning outside production")
}

// The choice is made before the database or the broker is touched: a refused start opens nothing.
func TestRun_RefusesTheStandInInProductionBeforeOpeningAnything(t *testing.T) {
	origDial, origPub, origMigrate := dialRabbit, newPublisher, migrate
	defer func() { dialRabbit, newPublisher, migrate = origDial, origPub, origMigrate }()
	touched := false
	dialRabbit = func(string) (*amqp.Connection, error) { touched = true; return nil, errors.New("must not be dialled") }
	newPublisher = func(string) (prabbit.Publisher, error) { touched = true; return nil, errors.New("must not be dialled") }
	migrate = func(string) error { touched = true; return errors.New("must not migrate") }

	err := run(context.Background(), envWith(map[string]string{
		"APP_ENV": "production",
		// A production issuer is https: the plain-http test issuer would be refused first.
		"AUTH_ISSUER_URL": "https://issuer.example/",
		"DB_URL":          "postgres://nobody:nothing@unreachable.invalid:5432/none?sslmode=disable&connect_timeout=1",
	}))

	require.Error(t, err)
	assert.ErrorContains(t, err, "refused with APP_ENV=production")
	assert.False(t, touched)

	err = run(context.Background(), envWith(map[string]string{"RESOURCE_INVENTORY_PROVIDER": "netcracker"}))
	assert.ErrorContains(t, err, "is unknown")
	assert.False(t, touched)
}

// The fixture seed is refused in production even when the stand-in is allowed, before anything connects.
func TestRun_RefusesTheSeedInProductionBeforeOpeningAnything(t *testing.T) {
	origDial, origPub, origMigrate := dialRabbit, newPublisher, migrate
	defer func() { dialRabbit, newPublisher, migrate = origDial, origPub, origMigrate }()
	touched := false
	dialRabbit = func(string) (*amqp.Connection, error) { touched = true; return nil, errors.New("must not be dialled") }
	newPublisher = func(string) (prabbit.Publisher, error) { touched = true; return nil, errors.New("must not be dialled") }
	migrate = func(string) error { touched = true; return errors.New("must not migrate") }

	err := run(context.Background(), envWith(map[string]string{
		"APP_ENV":                          "production",
		"AUTH_ISSUER_URL":                  "https://issuer.example/",
		"RESOURCE_INVENTORY_ALLOW_STANDIN": "true",
		"RESOURCE_STANDIN_SEED_POOLS":      "true",
		"DB_URL":                           "postgres://nobody:nothing@unreachable.invalid:5432/none?sslmode=disable&connect_timeout=1",
	}))

	require.Error(t, err)
	assert.ErrorContains(t, err, "RESOURCE_STANDIN_SEED_POOLS is refused with APP_ENV=production")
	assert.False(t, touched)
}

// runUntilServing starts the service on the database and returns its base URL and the function that
// stops it and returns its result.
func runUntilServing(t *testing.T, overrides map[string]string) (base string, stop func() error) {
	t.Helper()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	overrides["HTTP_PORT"] = testProbePort
	go func() { done <- run(ctx, envWith(overrides)) }()
	port := probePort()
	waitProbe(t, port, "/healthz", http.StatusOK)
	return "http://127.0.0.1:" + port, func() error { cancel(); return <-done }
}

func poolTotal(t *testing.T, base, spec string) float64 {
	t.Helper()
	resp, err := http.Get(base + "/tmf-api/resourcePoolManagement/v1/pool/" + spec)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var pool map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&pool))
	return pool["capacity"].(map[string]any)["total"].(float64)
}

// The stand-in stock is the inventory's, not the migrations': empty unless the seed option loads it,
// and an operator's pool is never reseeded over.
func TestRun_TheStandInStockIsSeededOnlyOnRequestAndOnlyOnce(t *testing.T) {
	dbURL := newDatabase(t, "allocation_seed")

	base, stop := runUntilServing(t, map[string]string{"DB_URL": dbURL, "RESOURCE_STANDIN_SEED_POOLS": "false"})
	assert.Zero(t, poolTotal(t, base, "RS_PORT"), "the migrations seed no pool")
	require.NoError(t, stop())

	base, stop = runUntilServing(t, map[string]string{"DB_URL": dbURL, "RESOURCE_STANDIN_SEED_POOLS": "true"})
	assert.EqualValues(t, 8, poolTotal(t, base, "RS_PORT"))
	assert.EqualValues(t, 8, poolTotal(t, base, "RS_VLAN"))
	assert.EqualValues(t, 8, poolTotal(t, base, "RS_ONT"))
	resp, err := http.Post(base+"/tmf-api/resourcePoolManagement/v1/pool/RS_PORT/resource", "application/json", bytes.NewReader([]byte(`{"name":"OLT-02/1/1"}`)))
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.NoError(t, stop())

	// A restart with the option on finds stock and loads nothing more.
	base, stop = runUntilServing(t, map[string]string{"DB_URL": dbURL, "RESOURCE_STANDIN_SEED_POOLS": "true"})
	assert.EqualValues(t, 9, poolTotal(t, base, "RS_PORT"), "the operator's resource is kept and no fixture is added again")
	require.NoError(t, stop())
}

func TestRun_FailsWhenTheStandInStockCannotBeSeeded(t *testing.T) {
	origMigrate := migrate
	defer func() { migrate = origMigrate }()
	migrate = func(string) error { return nil } // the database has no tables

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "allocation_noseed")}))

	require.Error(t, err)
	assert.ErrorContains(t, err, "failed to read the pool of RS_PORT")
}
