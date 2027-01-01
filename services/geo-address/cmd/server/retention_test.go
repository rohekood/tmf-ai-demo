package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestReadRetentionConfigDefaults(t *testing.T) {
	cfg, err := readRetentionConfig(envOf(nil))
	require.NoError(t, err)
	assert.Equal(t, 365*24*time.Hour, cfg.period)
	assert.Equal(t, time.Hour, cfg.interval)
}

func TestReadRetentionConfigReadsTheSettings(t *testing.T) {
	cfg, err := readRetentionConfig(envOf(map[string]string{"GEO_ADDRESS_RETENTION_DAYS": " 30 ", "GEO_ADDRESS_PRUNE_INTERVAL": "10m"}))
	require.NoError(t, err)
	assert.Equal(t, 30*24*time.Hour, cfg.period)
	assert.Equal(t, 10*time.Minute, cfg.interval)

	cfg, err = readRetentionConfig(envOf(map[string]string{"GEO_ADDRESS_RETENTION_DAYS": "7"}))
	require.NoError(t, err)
	assert.Equal(t, domain.RetentionMin, cfg.period, "the shortest period is accepted")
	cfg, err = readRetentionConfig(envOf(map[string]string{"GEO_ADDRESS_RETENTION_DAYS": "3650"}))
	require.NoError(t, err)
	assert.Equal(t, domain.RetentionMax, cfg.period, "the longest period is accepted")
}

func TestReadRetentionConfigRefusesBadValues(t *testing.T) {
	for name, e := range map[string]map[string]string{
		"days not a number":  {"GEO_ADDRESS_RETENTION_DAYS": "a year"},
		"days below the min": {"GEO_ADDRESS_RETENTION_DAYS": "6"},
		"days zero":          {"GEO_ADDRESS_RETENTION_DAYS": "0"},
		"days negative":      {"GEO_ADDRESS_RETENTION_DAYS": "-5"},
		"days above the max": {"GEO_ADDRESS_RETENTION_DAYS": "3651"},
		"interval garbage":   {"GEO_ADDRESS_PRUNE_INTERVAL": "often"},
		"interval too short": {"GEO_ADDRESS_PRUNE_INTERVAL": "30s"},
	} {
		_, err := readRetentionConfig(envOf(e))
		assert.ErrorContains(t, err, "invalid GEO_ADDRESS_", name)
	}
}

func TestRun_RejectsAnInvalidRetention(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"GEO_ADDRESS_RETENTION_DAYS": "1"}))
	assert.ErrorContains(t, err, "GEO_ADDRESS_RETENTION_DAYS")
}

// run starts the retention job with the configured interval and waits for it to stop at shutdown.
func TestRun_StartsTheRetentionJobAndStopsItAtShutdown(t *testing.T) {
	started := make(chan time.Duration, 1)
	stopped := make(chan struct{})
	old := runPrune
	runPrune = func(ctx context.Context, job *usecase.PruneRegister, interval time.Duration) {
		started <- interval
		<-ctx.Done()
		time.Sleep(200 * time.Millisecond) // a job that takes a moment to wind down: run must wait for it
		close(stopped)
	}
	t.Cleanup(func() { runPrune = old })

	_, stop := startService(t, map[string]string{"DB_URL": newDatabase(t, "retention_job"), "GEO_ADDRESS_PRUNE_INTERVAL": "7m"})
	select {
	case interval := <-started:
		assert.Equal(t, 7*time.Minute, interval)
	case <-time.After(30 * time.Second):
		t.Fatal("the retention job did not start")
	}
	stop()
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the retention job stopped")
	}
}

// End to end, through the real wiring: an address the register holds past the retention period is
// gone (404) and the job deletes it and redacts its audit copies.
func TestRun_ExpiredAddressAnswers404AndIsPruned(t *testing.T) {
	url := newDatabase(t, "retention_e2e")
	env := map[string]string{"DB_URL": url, "GEO_ADDRESS_RETENTION_DAYS": "7", "GEO_ADDRESS_PRUNE_INTERVAL": "1m"}
	ran := make(chan struct{}, 1)
	old := runPrune
	runPrune = func(ctx context.Context, job *usecase.PruneRegister, _ time.Duration) {
		<-ran
		_ = job.Run(ctx)
		<-ctx.Done()
	}
	t.Cleanup(func() { runPrune = old })

	base, stop := startService(t, env)
	defer stop()
	api := base + "/tmf-api/geographicAddressManagement/v4/"
	valid := post(t, api+"geographicAddressValidation",
		`{"submittedGeographicAddress":{"streetName":"Expiring Allee","streetNr":"1","city":"Berlin"}}`)["validGeographicAddress"].(map[string]any)
	href := valid["href"].(string)
	code, _ := get(t, base+href)
	assert.Equal(t, 200, code)

	db := openTestDB(t, url)
	require.NoError(t, db.Exec(`UPDATE addresses SET last_seen_at = now() - interval '8 days'`).Error)
	code, _ = get(t, base+href)
	assert.Equal(t, 404, code, "an expired address answers 404 before the job has run")

	ran <- struct{}{}
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM addresses`).Scan(&n).Error)
		return n == 0
	}, 30*time.Second, 20*time.Millisecond, "the job did not delete the expired address")
	var leaked int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses' AND (original_data::text LIKE '%Expiring%' OR new_data::text LIKE '%Expiring%')`).Scan(&leaked).Error)
	assert.Zero(t, leaked, "the audit copies of the deleted address are redacted")
}

func openTestDB(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}
