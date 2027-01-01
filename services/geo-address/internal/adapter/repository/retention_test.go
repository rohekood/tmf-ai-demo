package repository_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
)

// ago moves the last_seen_at of every address (or of one, by street) back in time, as the passing
// of days would.
func ago(t *testing.T, db *gorm.DB, street string, interval string) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE addresses SET last_seen_at = now() - ?::interval WHERE street = ?`, interval, street).Error)
}

func lastSeen(t *testing.T, db *gorm.DB, street string) time.Time {
	t.Helper()
	var ts time.Time
	require.NoError(t, db.Raw(`SELECT last_seen_at FROM addresses WHERE street = ?`, street).Scan(&ts).Error)
	return ts
}

func auditCount(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses'`).Scan(&n).Error)
	return n
}

// refuseSQL makes every statement that contains part fail with err, however GORM runs it.
func refuseSQL(t *testing.T, db *gorm.DB, part string, err error) {
	t.Helper()
	refuseSQLWhen(t, db, part, func() error { return err })
}

// refuseSQLWhen fails the statements that contain part with the error verdict returns (nil lets
// the statement run).
func refuseSQLWhen(t *testing.T, db *gorm.DB, part string, verdict func() error) {
	t.Helper()
	check := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), part) {
			if err := verdict(); err != nil {
				_ = tx.AddError(err)
			}
		}
	}
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("test:refuse-raw-"+part, check))
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("test:refuse-query-"+part, check))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("test:refuse-row-"+part, check))
}

func street(n string) domain.Address {
	return domain.Address{Street: "Retention " + n, Number: "1", City: "Berlin"}
}

func TestRegisterStampsLastSeenAndARepeatInTheBucketWritesNothing(t *testing.T) {
	db := migratedDB(t, "geo_ret_bucket")
	reg := repository.NewRegister(db)
	ctx := context.Background()
	a := street("bucket")

	_, err := reg.Register(ctx, a)
	require.NoError(t, err)
	first := lastSeen(t, db, a.Street)
	assert.WithinDuration(t, time.Now(), first, time.Minute)

	_, err = reg.Register(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, first, lastSeen(t, db, a.Street), "seen again within the bucket: no write")

	ago(t, db, a.Street, "23 hours")
	old := lastSeen(t, db, a.Street)
	_, err = reg.Register(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, old, lastSeen(t, db, a.Street), "23 hours is still the same bucket")
}

func TestRegisterAgainMovesLastSeenWithoutAuditNoise(t *testing.T) {
	db := migratedDB(t, "geo_ret_touch_register")
	reg := repository.NewRegister(db)
	ctx := context.Background()
	a := street("touch")
	id, err := reg.Register(ctx, a)
	require.NoError(t, err)
	ago(t, db, a.Street, "2 days")
	require.Equal(t, 1, auditCount(t, db), "only the insert is audited")

	again, err := reg.Register(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, id, again)
	assert.WithinDuration(t, time.Now(), lastSeen(t, db, a.Street), time.Minute)
	assert.Equal(t, 1, auditCount(t, db), "a touch adds no audit row")
}

func TestFindMovesLastSeenOnlyOutsideTheBucket(t *testing.T) {
	db := migratedDB(t, "geo_ret_touch_find")
	reg := repository.NewRegister(db)
	ctx := context.Background()
	a := street("find")
	id, err := reg.Register(ctx, a)
	require.NoError(t, err)

	fresh := lastSeen(t, db, a.Street)
	_, err = reg.Find(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, fresh, lastSeen(t, db, a.Street), "a read inside the bucket writes nothing")

	ago(t, db, a.Street, "3 days")
	got, err := reg.Find(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, a, got)
	assert.WithinDuration(t, time.Now(), lastSeen(t, db, a.Street), time.Minute, "a read counts as seeing the address")
	assert.Equal(t, 1, auditCount(t, db), "and is not audited")
}

func TestFindFailsWhenTheTouchFails(t *testing.T) {
	db := migratedDB(t, "geo_ret_touch_fail")
	reg := repository.NewRegister(db)
	a := street("touchfail")
	id, err := reg.Register(context.Background(), a)
	require.NoError(t, err)
	ago(t, db, a.Street, "3 days")
	refuseSQL(t, db, "SET last_seen_at", errors.New("touch refused"))
	_, err = reg.Find(context.Background(), id)
	assert.ErrorContains(t, err, "db touch address failed")
	assert.ErrorContains(t, err, "touch refused")
	assert.NotErrorIs(t, err, domain.ErrUnknownAddress)
}

// An expired address is unknown the moment its period ends, not when the job gets to it, and
// validating it again revives it under the same id.
func TestExpiredAddressIsUnknownAndValidatingItAgainRevivesIt(t *testing.T) {
	db := migratedDB(t, "geo_ret_expired")
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour))
	ctx := context.Background()
	a := street("expired")
	id, err := reg.Register(ctx, a)
	require.NoError(t, err)

	ago(t, db, a.Street, "29 days")
	_, err = reg.Find(ctx, id)
	require.NoError(t, err, "inside the period")

	ago(t, db, a.Street, "31 days")
	_, err = reg.Find(ctx, id)
	assert.ErrorIs(t, err, domain.ErrUnknownAddress)
	assert.Equal(t, 1, rows(t, db), "the row is still there until the job runs")

	again, err := reg.Register(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, id, again)
	_, err = reg.Find(ctx, id)
	require.NoError(t, err)
}

func TestPruneDeletesExpiredAddressesOnlyInBatches(t *testing.T) {
	db := migratedDB(t, "geo_ret_prune")
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour), repository.WithPruneBatch(2))
	ctx := context.Background()
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		_, err := reg.Register(ctx, street(n))
		require.NoError(t, err)
	}
	for _, n := range []string{"a", "b", "c", "d"} {
		ago(t, db, street(n).Street, "40 days")
	}
	ago(t, db, street("e").Street, "29 days")

	n, err := reg.Prune(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 4, n, "two full batches and the empty one that ends the run")
	assert.Equal(t, 1, rows(t, db))

	n, err = reg.Prune(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	_, err = reg.Register(ctx, street("e"))
	require.NoError(t, err)
	assert.Equal(t, 1, rows(t, db))
}

func TestPruneRedactsTheAuditCopiesOfTheDeletedAddresses(t *testing.T) {
	db := migratedDB(t, "geo_ret_audit")
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour))
	ctx := context.Background()
	gone, kept := street("gone"), street("kept")
	goneID, err := reg.Register(ctx, gone)
	require.NoError(t, err)
	keptID, err := reg.Register(ctx, kept)
	require.NoError(t, err)
	ago(t, db, gone.Street, "40 days")

	n, err := reg.Prune(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	var rowsOfGone, carriers int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses'
		AND (original_data::text LIKE '%Retention gone%' OR new_data::text LIKE '%Retention gone%'
		  OR original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE '%Retention gone%')`, "%"+goneID+"%", "%"+goneID+"%").Scan(&carriers).Error)
	assert.Zero(t, carriers, "no street and not even the id of the deleted address is left in the audit table")

	type auditRow struct {
		Action       string
		UserName     string
		OriginalData *string
		NewData      *string
		Query        *string
	}
	var all []auditRow
	require.NoError(t, db.Raw(`SELECT action, user_name, original_data::text AS original_data, new_data::text AS new_data, query
		FROM audit.logged_actions WHERE table_name = 'addresses' AND (original_data ->> 'redacted' = 'true' OR new_data ->> 'redacted' = 'true')
		ORDER BY action_tstamp_clk`).Scan(&all).Error)
	require.Len(t, all, 2, "the insert and the delete of the address are redacted in place, not deleted")
	assert.Equal(t, "I", all[0].Action)
	assert.Equal(t, "D", all[1].Action)
	for _, r := range all {
		assert.Equal(t, "system.geo-address", r.UserName, "the pruner is the system, attributed as such")
		assert.Nil(t, r.Query)
		data := r.NewData
		if data == nil {
			data = r.OriginalData
		}
		require.NotNil(t, data)
		for _, personal := range []string{"street", "number", "city", "zip", "country", "fingerprint"} {
			assert.NotContains(t, *data, `"`+personal+`"`)
		}
		assert.Contains(t, *data, `"id": "erased-`)
		assert.Contains(t, *data, "last_seen_at")
	}
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses' AND new_data::text LIKE '%Retention kept%'`).Scan(&rowsOfGone).Error)
	assert.Equal(t, 1, rowsOfGone, "the audit copy of an address that stays is untouched")
	_, err = reg.Find(ctx, keptID)
	require.NoError(t, err)
}

// The redaction whitelist keeps every column of the register except the personal ones: a column
// added later must be decided here, not leak into a redacted audit copy by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := migratedDB(t, "geo_ret_whitelist")
	var cols []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'addresses' AND table_schema = 'public' ORDER BY ordinal_position`).Scan(&cols).Error)
	personal := map[string]bool{"fingerprint": true, "street": true, "number": true, "city": true, "zip": true, "country": true}
	kept := map[string]bool{"id": true}
	for _, k := range []string{"created_at", "updated_at", "last_seen_at"} {
		kept[k] = true
	}
	for _, c := range cols {
		assert.True(t, personal[c] != kept[c], "column %s must be either kept or dropped by the audit redaction, not both or neither", c)
	}
}

func TestPruneBatchRollsBackWhenTheRedactionFails(t *testing.T) {
	db := migratedDB(t, "geo_ret_redact_fail")
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour))
	_, err := reg.Register(context.Background(), street("rollback"))
	require.NoError(t, err)
	ago(t, db, street("rollback").Street, "40 days")
	refuseSQL(t, db, "redact_subject", errors.New("redact refused"))

	n, err := reg.Prune(context.Background())
	assert.ErrorContains(t, err, "db prune addresses failed")
	assert.ErrorContains(t, err, "redact refused")
	assert.Zero(t, n)
	assert.Equal(t, 1, rows(t, db), "an address whose audit copies could not be redacted is not deleted")
}

func TestPruneReportsAFailedDelete(t *testing.T) {
	db := migratedDB(t, "geo_ret_delete_fail")
	reg := repository.NewRegister(db)
	refuseSQL(t, db, "DELETE FROM addresses", errors.New("delete refused"))
	n, err := reg.Prune(context.Background())
	assert.ErrorContains(t, err, "delete refused")
	assert.Zero(t, n)
}

func TestPruneReportsADatabaseFailure(t *testing.T) {
	reg := repository.NewRegister(migratedDB(t, "geo_ret_prune_fail"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := reg.Prune(cancelled)
	assert.ErrorContains(t, err, "db prune addresses failed")
}

// A failure in a later batch still reports what the earlier ones deleted.
func TestPruneReportsWhatEarlierBatchesDeleted(t *testing.T) {
	db := migratedDB(t, "geo_ret_partial")
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour), repository.WithPruneBatch(1))
	for _, n := range []string{"p1", "p2"} {
		_, err := reg.Register(context.Background(), street(n))
		require.NoError(t, err)
		ago(t, db, street(n).Street, "40 days")
	}
	var mu sync.Mutex
	redactions := 0
	refuseSQLWhen(t, db, "redact_subject", func() error {
		mu.Lock()
		defer mu.Unlock()
		if redactions++; redactions == 2 {
			return errors.New("second redact refused")
		}
		return nil
	})
	n, err := reg.Prune(context.Background())
	assert.ErrorContains(t, err, "second redact refused")
	assert.EqualValues(t, 1, n)
	assert.Equal(t, 1, rows(t, db))
}

// A row another replica holds a lock on is skipped, not waited for: the replicas never block one
// another and each address is deleted by exactly one of them.
func TestPruneSkipsARowAnotherTransactionHolds(t *testing.T) {
	db := migratedDB(t, "geo_ret_skip_locked")
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour))
	_, err := reg.Register(context.Background(), street("locked"))
	require.NoError(t, err)
	ago(t, db, street("locked").Street, "40 days")

	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec(`SELECT 1 FROM addresses FOR UPDATE`).Error)

	// Bounded: a prune that waited for the lock instead of skipping it would fail at the deadline.
	bounded, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	n, err := reg.Prune(bounded)
	require.NoError(t, err)
	assert.Zero(t, n, "the locked row is skipped")
	require.NoError(t, tx.Commit().Error)

	n, err = reg.Prune(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
}

// A registration that holds the row wins against the pruner: it sees the address again, so the
// address is no longer expired.
func TestRegisterRevivesAnAddressThePrunerIsAboutToDelete(t *testing.T) {
	db := migratedDB(t, "geo_ret_revive_race")
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour))
	a := street("race")
	id, err := reg.Register(context.Background(), a)
	require.NoError(t, err)
	ago(t, db, a.Street, "40 days")

	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec(`UPDATE addresses SET last_seen_at = now()`).Error)
	bounded, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	n, err := reg.Prune(bounded)
	require.NoError(t, err)
	assert.Zero(t, n, "the row is locked by the registration")
	require.NoError(t, tx.Commit().Error)

	n, err = reg.Prune(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n, "and once it has committed the address is fresh")
	got, err := reg.Find(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, a, got)
}

// Several replicas pruning at once delete every expired address exactly once between them.
func TestPruneConcurrentReplicasDeleteEachAddressOnce(t *testing.T) {
	db := migratedDB(t, "geo_ret_replicas")
	ctx := context.Background()
	const total, replicas = 12, 4
	seed := repository.NewRegister(db)
	for i := range total {
		a := street(string(rune('a' + i)))
		_, err := seed.Register(ctx, a)
		require.NoError(t, err)
		ago(t, db, a.Street, "400 days")
	}
	counts := make([]int64, replicas)
	errs := make([]error, replicas)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			counts[i], errs[i] = repository.NewRegister(db, repository.WithPruneBatch(3)).Prune(ctx)
		}()
	}
	close(start)
	wg.Wait()
	var sum int64
	for i := range replicas {
		require.NoError(t, errs[i])
		sum += counts[i]
	}
	assert.EqualValues(t, total, sum)
	assert.Zero(t, rows(t, db))
	var redacted int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses' AND action = 'D' AND original_data ->> 'redacted' = 'true'`).Scan(&redacted).Error)
	assert.Equal(t, total, redacted, "each delete is redacted once")
}

// Touching last_seen_at is not audited, but any other change to an address still is.
func TestAuditTriggerIgnoresOnlyLastSeenAt(t *testing.T) {
	db := migratedDB(t, "geo_ret_trigger")
	_, err := repository.NewRegister(db).Register(context.Background(), street("trigger"))
	require.NoError(t, err)
	require.Equal(t, 1, auditCount(t, db))

	require.NoError(t, db.Exec(`UPDATE addresses SET last_seen_at = now() - interval '5 days'`).Error)
	assert.Equal(t, 1, auditCount(t, db))
	require.NoError(t, db.Exec(`UPDATE addresses SET street = 'Renamed'`).Error)
	assert.Equal(t, 2, auditCount(t, db), "a change of the street is audited")
	require.NoError(t, db.Exec(`UPDATE addresses SET last_seen_at = now(), city = 'Bonn'`).Error)
	assert.Equal(t, 3, auditCount(t, db), "a touch together with another change is audited")
}

// The committed migration 000008 is the kit's rendering of its template for the register's
// whitelist: a hand edit or a changed template shows here.
func TestMigration000008IsTheKitsTemplate(t *testing.T) {
	up, down, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER",
		Tables:  []erasure.AuditTable{{Name: "addresses", IDKeys: []string{"id"}, Keep: []string{"created_at", "updated_at", "last_seen_at"}}},
	})
	require.NoError(t, err)
	gotUp, err := os.ReadFile("../../infrastructure/postgres/migrations/000008_audit_redact_subject.up.sql")
	require.NoError(t, err)
	gotDown, err := os.ReadFile("../../infrastructure/postgres/migrations/000008_audit_redact_subject.down.sql")
	require.NoError(t, err)
	assert.Equal(t, up, string(gotUp))
	assert.Equal(t, down, string(gotDown))
}
