package repository_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
)

var berlin = domain.Address{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115", Country: "DE"}

func rows(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM addresses`).Scan(&n).Error)
	return n
}

func TestRegisterIssuesARandomIDAndFindReturnsTheAddress(t *testing.T) {
	db := migratedDB(t, "geo_register_basic")
	reg := repository.NewRegister(db)
	ctx := context.Background()

	id, err := reg.Register(ctx, berlin)
	require.NoError(t, err)
	assert.True(t, domain.IsAddressID(id))
	for _, part := range []string{"Main", "Berlin", "10115"} {
		assert.NotContains(t, id, part)
	}

	got, err := reg.Find(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, berlin, got)

	again, err := reg.Register(ctx, berlin)
	require.NoError(t, err)
	assert.Equal(t, id, again, "an address keeps its id")
	assert.Equal(t, 1, rows(t, db))

	other, err := reg.Register(ctx, domain.Address{Street: "Main St", Number: "2", City: "Berlin", Zip: "10115", Country: "DE"})
	require.NoError(t, err)
	assert.NotEqual(t, id, other)
	assert.Equal(t, 2, rows(t, db))
}

func TestRegisterStoresTheLongestAddress(t *testing.T) {
	db := migratedDB(t, "geo_register_long")
	reg := repository.NewRegister(db)
	long := strings.Repeat("ü", 200)
	a := domain.Address{Street: long, Number: long, City: long, Zip: "1234567890", Country: long}
	require.Empty(t, domain.Validate(a))

	id, err := reg.Register(context.Background(), a)
	require.NoError(t, err)
	got, err := reg.Find(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, a, got)
}

func TestFindUnknown(t *testing.T) {
	reg := repository.NewRegister(migratedDB(t, "geo_register_unknown"))
	_, err := reg.Find(context.Background(), "00000000-0000-4000-8000-000000000001")
	assert.ErrorIs(t, err, domain.ErrUnknownAddress)
}

// An id that is not a canonical UUID is unknown without a query: the register here has no
// database at all, so a query would panic.
func TestFindNonCanonicalIDNeverTouchesTheDatabase(t *testing.T) {
	reg := repository.NewRegister(nil)
	for _, id := range []string{"", "nope", "00000000-0000-4000-8000-00000000000G", strings.Repeat("a", 5000)} {
		_, err := reg.Find(context.Background(), id)
		assert.ErrorIs(t, err, domain.ErrUnknownAddress, id)
	}
}

func TestDatabaseFailuresAreReported(t *testing.T) {
	reg := repository.NewRegister(migratedDB(t, "geo_register_failures"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := reg.Register(cancelled, berlin)
	assert.ErrorContains(t, err, "db register address failed")
	_, err = reg.Find(cancelled, "00000000-0000-4000-8000-000000000001")
	assert.ErrorContains(t, err, "db find address failed")
	assert.NotErrorIs(t, err, domain.ErrUnknownAddress)
}

// A write the schema refuses (the address is longer than the column) is an error, and the
// transaction leaves nothing behind.
func TestRegisterRefusedByTheSchemaStoresNothing(t *testing.T) {
	db := migratedDB(t, "geo_register_refused")
	_, err := repository.NewRegister(db).Register(context.Background(), domain.Address{Street: strings.Repeat("x", 201), City: "Berlin"})
	assert.ErrorContains(t, err, "db register address failed")
	assert.Zero(t, rows(t, db))
}

// The row that made the insert conflict can be gone when the id is read back (it cannot be
// deleted through the service, but the register must not invent an id for a row that is not
// there): the callback deletes it between the insert and the read, inside the same transaction.
func TestRegisterFailsRatherThanInventAnIDWhenTheRowVanishes(t *testing.T) {
	db := migratedDB(t, "geo_register_vanish")
	require.NoError(t, db.Exec(`INSERT INTO addresses (id, fingerprint, street, city) VALUES (?, ?, 'Main St', 'Berlin')`,
		"00000000-0000-4000-8000-0000000000aa", domain.Address{Street: "Main St", City: "Berlin"}.Key()).Error)
	require.NoError(t, db.Callback().Create().After("gorm:create").Register("test:vanish", func(tx *gorm.DB) {
		if tx.Error == nil && tx.RowsAffected == 0 {
			_, _ = tx.Statement.ConnPool.ExecContext(tx.Statement.Context, `DELETE FROM addresses`)
		}
	}))

	id, err := repository.NewRegister(db).Register(context.Background(), domain.Address{Street: "Main St", City: "Berlin"})
	assert.Empty(t, id)
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

// waitForBlockedInsert returns once a backend is blocked on a lock inside the register's insert,
// which is the moment the second registration is provably waiting on the first. Bounded.
func waitForBlockedInsert(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'INSERT INTO "addresses"%'`).Scan(&n).Error)
		return n == 1
	}, 30*time.Second, 10*time.Millisecond, "the second registration never blocked on the first")
}

func result[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatal("the second registration did not finish after the first one ended")
		panic("unreachable")
	}
}

type registered struct {
	id  string
	err error
}

// startBlockedRegistration holds an uncommitted insert of berlin in tx, starts a registration of
// the same address, and returns once that registration is waiting on tx's row.
func startBlockedRegistration(t *testing.T, db *gorm.DB, holderID string) (tx *gorm.DB, second <-chan registered) {
	t.Helper()
	tx = db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec(`INSERT INTO addresses (id, fingerprint, street, number, city, zip, country) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		holderID, berlin.Key(), berlin.Street, berlin.Number, berlin.City, berlin.Zip, berlin.Country).Error)

	ch := make(chan registered, 1)
	go func() {
		id, err := repository.NewRegister(db).Register(context.Background(), berlin)
		ch <- registered{id, err}
	}()
	waitForBlockedInsert(t, db)
	return tx, ch
}

// Two registrations of one address racing, made deterministic: the first has inserted but not
// committed, the second is proven to be waiting on it, then the first commits. The second must
// return the first's id and store nothing. A check-then-insert, or an insert that does not
// tolerate the conflict, fails here (the second would see no row, then fail on the unique index).
func TestRegisterWaitsForAConcurrentInsertAndReturnsItsID(t *testing.T) {
	db := migratedDB(t, "geo_register_race_commit")
	const holder = "00000000-0000-4000-8000-0000000000bb"
	tx, second := startBlockedRegistration(t, db, holder)
	require.NoError(t, tx.Commit().Error)

	got := result(t, second)
	require.NoError(t, got.err)
	assert.Equal(t, holder, got.id)
	assert.Equal(t, 1, rows(t, db))
}

// The first registration rolls back instead: the waiting one then inserts the address itself.
func TestRegisterInsertsWhenAConcurrentInsertRollsBack(t *testing.T) {
	db := migratedDB(t, "geo_register_race_rollback")
	const holder = "00000000-0000-4000-8000-0000000000cc"
	tx, second := startBlockedRegistration(t, db, holder)
	require.NoError(t, tx.Rollback().Error)

	got := result(t, second)
	require.NoError(t, got.err)
	assert.NotEqual(t, holder, got.id)
	assert.True(t, domain.IsAddressID(got.id))
	assert.Equal(t, 1, rows(t, db))
	found, err := repository.NewRegister(db).Find(context.Background(), got.id)
	require.NoError(t, err)
	assert.Equal(t, berlin, found)
}

// Many replicas registering one address at once all get one id and one row. Every outcome of the
// race is correct, so this cannot flake; the two tests above are what prove the guard.
func TestRegisterConcurrentlyGivesOneID(t *testing.T) {
	db := migratedDB(t, "geo_register_race_many")
	reg := repository.NewRegister(db)
	const n = 8
	ids := make([]string, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ids[i], errs[i] = reg.Register(context.Background(), berlin)
		}()
	}
	close(start)
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i])
		assert.Equal(t, ids[0], ids[i])
	}
	assert.Equal(t, 1, rows(t, db))
}

func auditUsers(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'addresses' ORDER BY action_tstamp_clk`).Scan(&users).Error)
	return users
}

// The insert is audited as the user the context carries, else as the service's system user; a
// repeated registration changes nothing and so adds no audit row.
func TestRegisterIsAudited(t *testing.T) {
	db := migratedDB(t, "geo_register_audit")
	reg := repository.NewRegister(db)

	_, err := reg.Register(context.Background(), berlin)
	require.NoError(t, err)
	_, err = reg.Register(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice"), domain.Address{Street: "Side St", City: "Bonn"})
	require.NoError(t, err)
	_, err = reg.Register(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob"), berlin)
	require.NoError(t, err)

	assert.Equal(t, []string{"system.geo-address", "alice"}, auditUsers(t, db))
}

// A registration whose audit user cannot be set fails and stores nothing: the write must never
// reach the audited table unattributed.
func TestRegisterFailsWhenTheAuditUserCannotBeSet(t *testing.T) {
	db := migratedDB(t, "geo_register_audit_fail")
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("test:refuse-set-config", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "set_config") {
			_ = tx.AddError(errors.New("set_config refused"))
		}
	}))

	_, err := repository.NewRegister(db).Register(context.Background(), berlin)
	assert.ErrorContains(t, err, "set_config refused")
	assert.Zero(t, rows(t, db))
}
