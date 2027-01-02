package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/billing-invoicing/internal/adapter/repository"
)

func TestCycleFromEnv_DefaultsAreOffTheFirstOfTheMonthAndHourly(t *testing.T) {
	s, err := cycleFromEnv(envOf(nil))
	require.NoError(t, err)
	assert.False(t, s.enabled, "no bill is made by itself until an operator turns the cycle on")
	assert.Equal(t, 1, s.day)
	assert.Equal(t, time.Hour, s.interval)
}

func TestCycleFromEnv_ReadsEverySetting(t *testing.T) {
	s, err := cycleFromEnv(envOf(map[string]string{"BILL_CYCLE_ENABLED": "true", "BILL_CYCLE_DAY": "28", "BILL_CYCLE_INTERVAL": "5m"}))
	require.NoError(t, err)
	assert.Equal(t, cycleSettings{enabled: true, day: 28, interval: 5 * time.Minute}, s)
}

func TestCycleFromEnv_RefusesWhatIsNotACycle(t *testing.T) {
	for env, bad := range map[string][]string{
		"BILL_CYCLE_ENABLED":  {"soon"},
		"BILL_CYCLE_DAY":      {"first", "0", "-1", "29", "31"},
		"BILL_CYCLE_INTERVAL": {"often", "0s"},
	} {
		for _, v := range bad {
			_, err := cycleFromEnv(envOf(map[string]string{env: v}))
			assert.ErrorContains(t, err, env, env+"="+v)
		}
	}
}

func TestRun_RefusesInvalidCycleSettingsBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"BILL_CYCLE_DAY": "31", "DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"}))
	assert.ErrorContains(t, err, "BILL_CYCLE_DAY")
	assert.NotContains(t, err.Error(), "connect")
}

// knowAccounts makes the service know the accounts as it does once an order of each completed
// (the consumer of evt.order.management.completed records the order's saga).
func knowAccounts(t *testing.T, dbURL string, accounts ...string) {
	t.Helper()
	require.NoError(t, repository.Migrate(dbURL), "the tables exist (a replica's own migration then finds nothing to do)")
	db := openDatabase(t, dbURL)
	for _, a := range accounts {
		require.NoError(t, db.Exec(`INSERT INTO order_sagas (order_id, billing_account_id, saga_id) VALUES (?, ?, ?)`, "order-"+a, a, "saga-"+a).Error)
	}
}

func openDatabase(t *testing.T, dbURL string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func countOf(t *testing.T, db *gorm.DB, query string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query).Scan(&n).Error)
	return n
}

// cycleWorld is a month that just ended: charges rated in it, the service's clock on the 2nd of
// the month after.
func cycleWorld(t *testing.T) (charged, second time.Time, setTime func(time.Time)) {
	t.Helper()
	now := time.Now().UTC()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
	second = first.Add(26 * time.Hour)
	return first.Add(-time.Hour), second, setClock(t, second)
}

// The periodic bill run, end to end on the real database and broker: two replicas, three accounts
// the service knows, Rating down at first. Nothing is billed while Rating is down and the accounts
// are tried again; when it answers, each account gets exactly one bill and one evt.bill.issued
// however many passes and replicas ran, and a record that the run is done.
func TestRun_TheCycleBillsEachKnownAccountOnceAcrossReplicasAndRetriesAFailedOne(t *testing.T) {
	charged, _, _ := cycleWorld(t)
	rating := &fakeRating{charges: feeOnly(3, charged), down: true}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_cycle")
	db := openDatabase(t, dbURL)
	logs := captureLog(t)
	env := map[string]string{"BILL_CYCLE_ENABLED": "true", "BILL_CYCLE_INTERVAL": "20ms"}
	replica(t, dbURL, rs.URL, aps.URL, env)
	replica(t, dbURL, rs.URL, aps.URL, env)
	knowAccounts(t, dbURL, "c1", "c2", "c3")
	require.Eventually(t, func() bool { return strings.Count(logs.String(), "the periodic bill run is enabled") == 2 }, 10*time.Second, 10*time.Millisecond)

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "periodic bill run failed") }, 10*time.Second, 10*time.Millisecond)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM bills`), "Rating is down: no bill")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM bill_cycle_runs`), "and nothing is recorded as done")

	rating.mu.Lock()
	rating.down = false
	rating.mu.Unlock()
	require.Eventually(t, func() bool { return countOf(t, db, `SELECT count(*) FROM bill_cycle_runs`) == 3 }, 30*time.Second, 25*time.Millisecond)
	time.Sleep(300 * time.Millisecond) // many passes at 20 ms on two replicas

	assert.Equal(t, int64(3), countOf(t, db, `SELECT count(*) FROM bills`), "one bill per account")
	assert.Equal(t, int64(3), countOf(t, db, `SELECT count(DISTINCT billing_account_id) FROM bills`))
	assert.Equal(t, int64(3), countOf(t, db, `SELECT count(*) FROM bill_lines`), "each charge on one bill")
	var period string
	require.NoError(t, db.Raw(`SELECT DISTINCT period FROM bills`).Scan(&period).Error)
	assert.Equal(t, cyclePeriodOf(t), period, "the month that ended")
	var ids []string
	require.NoError(t, db.Raw(`SELECT id FROM bills`).Scan(&ids).Error)
	for _, id := range ids {
		require.Eventually(t, func() bool { return countEvents(id, "evt.bill.issued") >= 1 }, 15*time.Second, 25*time.Millisecond)
		assert.Equal(t, 1, countEvents(id, "evt.bill.issued"), "announced once")
	}
}

// cyclePeriodOf is the month before the test clock's.
func cyclePeriodOf(t *testing.T) string {
	t.Helper()
	return clock().UTC().AddDate(0, -1, 0).Format("2006-01")
}

// Nothing is made before the cycle day, and from it on the accounts are billed.
func TestRun_TheCycleWaitsForItsDay(t *testing.T) {
	charged, second, setTime := cycleWorld(t)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(1, charged)})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_cycle_day")
	db := openDatabase(t, dbURL)
	knowAccounts(t, dbURL, "c1")
	replica(t, dbURL, rs.URL, aps.URL, map[string]string{"BILL_CYCLE_ENABLED": "true", "BILL_CYCLE_DAY": "5", "BILL_CYCLE_INTERVAL": "20ms"})

	time.Sleep(300 * time.Millisecond)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM bills`), "the 2nd is before the 5th")

	setTime(second.AddDate(0, 0, 3))
	require.Eventually(t, func() bool { return countOf(t, db, `SELECT count(*) FROM bills`) == 1 }, 30*time.Second, 25*time.Millisecond)
}

// The cycle is off unless BILL_CYCLE_ENABLED is true: a replica not told to run it never bills by
// itself, however due the cycle is, and the log says so.
func TestRun_TheCycleIsOffUnlessEnabled(t *testing.T) {
	charged, _, _ := cycleWorld(t)
	rs := httptest.NewServer(&fakeRating{charges: feeOnly(1, charged)})
	defer rs.Close()
	ap := newCollectingAP()
	aps := httptest.NewServer(ap)
	defer aps.Close()
	dbURL := newDatabase(t, "inv_cycle_off")
	db := openDatabase(t, dbURL)
	knowAccounts(t, dbURL, "c1")
	logs := captureLog(t)
	replica(t, dbURL, rs.URL, aps.URL, map[string]string{"BILL_CYCLE_INTERVAL": "20ms"})

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "the periodic bill run is disabled") }, 10*time.Second, 10*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM bills`))
}
