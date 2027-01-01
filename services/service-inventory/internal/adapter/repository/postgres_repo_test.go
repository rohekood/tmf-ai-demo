package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-inventory/internal/adapter/repository"
	"tmf/services/service-inventory/internal/core/domain"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// setupDB migrates the test database and returns a handle whose pool is closed with the test.
func setupDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbURL := strings.TrimSpace(dbURL)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	_ = m.Up()

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

var errInjected = errors.New("injected db failure")

// failWhen registers a callback on db that fails every statement of the given kind that touches
// needle. db comes from setupDB, so the callback only affects the calling test.
func failWhen(t *testing.T, db *gorm.DB, kind, needle string) {
	t.Helper()
	fn := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) || tx.Statement.Table == needle {
			_ = tx.AddError(errInjected)
		}
	}
	var err error
	switch kind {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register("fail:create:"+needle, fn)
	case "query":
		err = db.Callback().Query().Before("gorm:query").Register("fail:query:"+needle, fn)
	case "update":
		err = db.Callback().Update().Before("gorm:update").Register("fail:update:"+needle, fn)
	case "row": // Raw(...).Scan(...)
		err = db.Callback().Row().Before("gorm:row").Register("fail:row:"+needle, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newService(orderID, itemID, customer, state string, at time.Time) domain.Service {
	return domain.Service{
		ID: uuid.NewString(), ServiceOrderID: orderID, ServiceOrderItemID: itemID, ProductOrderID: uuid.NewString(),
		SagaID: uuid.NewString(), CustomerID: customer, SpecificationID: "CFS_HSI", State: state, CreatedAt: at,
	}
}

func TestCreateServices_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	s := newService(uuid.NewString(), "i1", "cust-"+uuid.NewString(), domain.StateActive, t0)
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s}))

	got, err := repo.GetService(context.Background(), s.ID)
	require.NoError(t, err)
	s.CreatedAt = got.CreatedAt
	assert.Equal(t, s, got)
	assert.WithinDuration(t, t0, got.CreatedAt, time.Second)
}

func TestCreateServices_NothingToStore(t *testing.T) {
	assert.NoError(t, repository.NewRepository(setupDB(t), testKeys).CreateServices(context.Background(), nil))
}

// A redelivered event builds new service ids for the same service order items: nothing may be
// stored twice, and another service order's item with the same id is a different service.
func TestCreateServices_IsIdempotentPerServiceOrderItem(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	orderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
	first := []domain.Service{newService(orderID, "i1", customer, "active", t0), newService(orderID, "i2", customer, "active", t0)}
	again := []domain.Service{newService(orderID, "i1", customer, "active", t0), newService(orderID, "i2", customer, "active", t0)}
	otherOrder := newService(uuid.NewString(), "i1", customer, "active", t0)

	require.NoError(t, repo.CreateServices(context.Background(), first))
	require.NoError(t, repo.CreateServices(context.Background(), again))
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{otherOrder}))

	got, total, err := repo.ListServices(context.Background(), domain.Filter{CustomerID: customer}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	ids := make([]string, len(got))
	for i, s := range got {
		ids[i] = s.ID
	}
	assert.ElementsMatch(t, []string{first[0].ID, first[1].ID, otherOrder.ID}, ids, "the first delivery's services are kept")
}

func TestCreateServices_AuditsTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	s := newService(uuid.NewString(), "i1", "c", "active", t0)

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repo.CreateServices(ctx, []domain.Service{s}))
	s2 := newService(uuid.NewString(), "i1", "c", "active", t0)
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s2}))

	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", s.ID).Scan(&user).Error)
	assert.Equal(t, "alice", user)
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", s2.ID).Scan(&user).Error)
	assert.Equal(t, "system.service-inventory", user)
}

func TestCreateServices_Failures(t *testing.T) {
	t.Run("set_config", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		err := repository.NewRepository(db, testKeys).CreateServices(context.Background(), []domain.Service{newService(uuid.NewString(), "i", "c", "active", t0)})
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("insert", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "services")
		err := repository.NewRepository(db, testKeys).CreateServices(context.Background(), []domain.Service{newService(uuid.NewString(), "i", "c", "active", t0)})
		assert.ErrorIs(t, err, errInjected)
	})
}

func TestGetService(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)

	_, err := repo.GetService(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	failWhen(t, db, "query", "services")
	_, err = repo.GetService(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func ids(services []domain.Service) []string {
	out := make([]string, len(services))
	for i, s := range services {
		out[i] = s.ID
	}
	return out
}

func TestListServices_FiltersByCustomerNewestFirstAndPages(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	mine, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	order := uuid.NewString()
	old, mid, recent := newService(order, "a", mine, "active", t0), newService(order, "b", mine, "active", t0.Add(time.Hour)), newService(order, "c", mine, "active", t0.Add(2*time.Hour))
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{old, recent, mid, newService(order, "d", other, "active", t0)}))

	got, total, err := repo.ListServices(context.Background(), domain.Filter{CustomerID: mine}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.Equal(t, []string{recent.ID, mid.ID, old.ID}, ids(got))

	got, total, err = repo.ListServices(context.Background(), domain.Filter{CustomerID: mine}, 1, 1)
	require.NoError(t, err)
	assert.Equal(t, 3, total, "the total ignores paging")
	assert.Equal(t, []string{mid.ID}, ids(got))

	all, allTotal, err := repo.ListServices(context.Background(), domain.Filter{}, 0, 500)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, allTotal, 4)
	assert.Equal(t, len(all), allTotal)
	assert.GreaterOrEqual(t, len(all), 4, "no filter lists everybody's services")
}

// The state filter narrows on its own and together with the customer; an empty field is no filter.
func TestListServices_FiltersByState(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	mine, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	order := uuid.NewString()
	active := newService(order, "a", mine, domain.StateActive, t0)
	terminated := newService(order, "b", mine, domain.StateTerminated, t0.Add(time.Hour))
	othersActive := newService(order, "c", other, domain.StateActive, t0.Add(2*time.Hour))
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{active, terminated, othersActive}))

	got, total, err := repo.ListServices(context.Background(), domain.Filter{CustomerID: mine, State: domain.StateActive}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Equal(t, []string{active.ID}, ids(got), "customer and state both apply")

	got, total, err = repo.ListServices(context.Background(), domain.Filter{CustomerID: mine, State: domain.StateTerminated}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Equal(t, []string{terminated.ID}, ids(got))

	got, total, err = repo.ListServices(context.Background(), domain.Filter{CustomerID: mine}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 2, total, "no state filter keeps every state")
	assert.Equal(t, []string{terminated.ID, active.ID}, ids(got))

	got, _, err = repo.ListServices(context.Background(), domain.Filter{State: domain.StateTerminated}, 0, 500)
	require.NoError(t, err)
	for _, s := range got {
		assert.Equal(t, domain.StateTerminated, s.State, "the state filter alone applies to every customer")
	}
	assert.Contains(t, ids(got), terminated.ID)
	assert.NotContains(t, ids(got), active.ID)
	assert.NotContains(t, ids(got), othersActive.ID)

	none, total, err := repo.ListServices(context.Background(), domain.Filter{CustomerID: mine, State: domain.StateDesigned}, 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, none)
}

func TestListServices_Failure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "query", "services")
	_, _, err := repository.NewRepository(db, testKeys).ListServices(context.Background(), domain.Filter{}, 0, 10)
	assert.ErrorIs(t, err, errInjected)
}

func TestListServices_PageQueryFailure(t *testing.T) {
	db := setupDB(t)
	// The COUNT has no LIMIT clause, so only the page query fails.
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail:page", func(tx *gorm.DB) {
		if _, paged := tx.Statement.Clauses["LIMIT"]; paged {
			_ = tx.AddError(errInjected)
		}
	}))
	_, _, err := repository.NewRepository(db, testKeys).ListServices(context.Background(), domain.Filter{}, 0, 10)
	assert.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "list services")
}

func stateOf(t *testing.T, repo interface {
	GetService(context.Context, string) (domain.Service, error)
}, id string) string {
	t.Helper()
	s, err := repo.GetService(context.Background(), id)
	require.NoError(t, err)
	return s.State
}

// A cancel terminates every non-terminated service of the product order and nothing else; a
// redelivery moves nothing, the update is audited and the state filter finds the result.
func TestTerminateForProductOrder_TerminatesOnlyThatOrdersServices(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	po := uuid.NewString()
	a, b, other := newService(uuid.NewString(), "1", customer, domain.StateActive, t0), newService(uuid.NewString(), "1", customer, domain.StateInactive, t0), newService(uuid.NewString(), "1", customer, domain.StateActive, t0)
	a.ProductOrderID, b.ProductOrderID = po, po
	already := newService(uuid.NewString(), "1", customer, domain.StateTerminated, t0)
	already.ProductOrderID = po
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{a, b, other, already}))

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	at := t0.Add(time.Hour)
	n, err := repo.TerminateForProductOrder(ctx, po, at)

	require.NoError(t, err)
	assert.Equal(t, 2, n, "the already terminated service is not counted")
	assert.Equal(t, domain.StateTerminated, stateOf(t, repo, a.ID))
	assert.Equal(t, domain.StateTerminated, stateOf(t, repo, b.ID))
	assert.Equal(t, domain.StateActive, stateOf(t, repo, other.ID), "another order's service is untouched")
	got, err := repo.GetService(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, t0, got.CreatedAt, "the creation date is kept")
	var updated time.Time
	require.NoError(t, db.Raw("SELECT updated_at FROM services WHERE id = ?", a.ID).Scan(&updated).Error)
	assert.WithinDuration(t, at, updated, time.Second)
	terminated, total, err := repo.ListServices(context.Background(), domain.Filter{CustomerID: customer, State: domain.StateTerminated}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.Len(t, terminated, 3)

	var user string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE action = 'U' AND original_data->>'id' = ? AND new_data->>'state' = 'terminated'`, a.ID).Scan(&user).Error)
	assert.Equal(t, "bob", user)
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE action = 'I' AND table_name = 'cancelled_product_orders' AND new_data->>'product_order_id' = ?`, po).Scan(&user).Error)
	assert.Equal(t, "bob", user, "the remembered cancel is audited too")

	n, err = repo.TerminateForProductOrder(context.Background(), po, at.Add(time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n, "a redelivery terminates nothing")
	var updates int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE action = 'U' AND original_data->>'id' = ?`, a.ID).Scan(&updates).Error)
	assert.Equal(t, 1, updates, "a redelivery writes no second update")
}

// The cancel of an order with no services is remembered, and the services that appear later
// (the completed event overtook by the cancel) are created terminated, never active. A service
// of another order, or of none, created at the same time stays active.
func TestCreateServices_AfterTheCancelIsBornTerminated(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	po := uuid.NewString()
	n, err := repo.TerminateForProductOrder(context.Background(), po, t0)
	require.NoError(t, err)
	assert.Zero(t, n)

	late := newService(uuid.NewString(), "1", "c", domain.StateActive, t0.Add(time.Minute))
	late.ProductOrderID = po
	elsewhere := newService(uuid.NewString(), "1", "c", domain.StateActive, t0)
	noOrder := newService(uuid.NewString(), "1", "c", domain.StateActive, t0)
	noOrder.ProductOrderID = ""
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{late, elsewhere, noOrder}))
	// A redelivery of the event changes nothing more.
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{late}))

	assert.Equal(t, domain.StateTerminated, stateOf(t, repo, late.ID))
	assert.Equal(t, domain.StateActive, stateOf(t, repo, elsewhere.ID))
	assert.Equal(t, domain.StateActive, stateOf(t, repo, noOrder.ID))
}

// An empty product order id (a service order created over REST) is not a cancel's business: its
// service is never matched by a cancel of the empty id either.
func TestCreateServices_WithoutProductOrdersTakesNoLockAndTerminatesNothing(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	s := newService(uuid.NewString(), "1", "c", domain.StateActive, t0)
	s.ProductOrderID = ""
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s}))
	assert.Equal(t, domain.StateActive, stateOf(t, repo, s.ID))
}

// The cancel and the creation of the same order's services run together: whatever the
// interleaving, no service of the cancelled order stays active.
func TestCreateAndTerminate_ConcurrentlyLeaveNothingActive(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	for i := 0; i < 20; i++ {
		po := uuid.NewString()
		s := newService(uuid.NewString(), "1", "c", domain.StateActive, t0)
		s.ProductOrderID = po
		errs := make(chan error, 2)
		go func() { errs <- repo.CreateServices(context.Background(), []domain.Service{s}) }()
		go func() { _, err := repo.TerminateForProductOrder(context.Background(), po, t0); errs <- err }()
		require.NoError(t, <-errs)
		require.NoError(t, <-errs)
		assert.Equal(t, domain.StateTerminated, stateOf(t, repo, s.ID), "round %d", i)
	}
}

// holdProductOrderLock takes the advisory lock of the product order (the key lockProductOrders
// uses) in a transaction on a connection of its own, and returns the function that commits it.
func holdProductOrderLock(t *testing.T, db *gorm.DB, po string) (release func()) {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(context.Background())
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "BEGIN")
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), "SELECT pg_advisory_xact_lock(hashtext($1))", "service-inventory:"+po)
	require.NoError(t, err)
	released := false
	release = func() {
		if released {
			return
		}
		released = true
		_, err := conn.ExecContext(context.Background(), "COMMIT")
		require.NoError(t, err)
		require.NoError(t, conn.Close())
	}
	t.Cleanup(release)
	return release
}

// waitingOnAdvisoryLocks polls pg_locks until n backends wait for an advisory lock.
func waitingOnAdvisoryLocks(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&waiting).Error)
		return waiting == n
	}, 10*time.Second, 20*time.Millisecond, "%d writers waiting on the advisory lock", n)
}

// The create-vs-cancel race is closed by the advisory lock of the product order, not by luck: while
// another transaction holds it, the creation and the cancel both block, and once it is released they
// take turns and end, in either order of arrival, with the order's service terminated. (The stress
// test above is probabilistic; this one fails every time the lock is removed: without it the
// writers do not wait.)
func TestCreateAndTerminate_BlockOnTheProductOrderLockInEitherOrder(t *testing.T) {
	for _, createFirst := range []bool{true, false} {
		name := "cancel arrives first"
		if createFirst {
			name = "creation arrives first"
		}
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db, testKeys)
			po := uuid.NewString()
			s := newService(uuid.NewString(), "1", "c", domain.StateActive, t0)
			s.ProductOrderID = po
			create := func() error { return repo.CreateServices(context.Background(), []domain.Service{s}) }
			cancel := func() error { _, err := repo.TerminateForProductOrder(context.Background(), po, t0); return err }
			first, second := cancel, create
			if createFirst {
				first, second = create, cancel
			}

			release := holdProductOrderLock(t, db, po)
			done := make(chan error, 2)
			go func() { done <- first() }()
			waitingOnAdvisoryLocks(t, db, 1)
			go func() { done <- second() }()
			waitingOnAdvisoryLocks(t, db, 2)

			// Both are parked on the lock: neither has written anything.
			select {
			case err := <-done:
				t.Fatalf("a writer went through while the product order lock was held: %v", err)
			default:
			}
			var rows int64
			require.NoError(t, db.Raw("SELECT count(*) FROM services WHERE product_order_id = ?", po).Scan(&rows).Error)
			assert.Zero(t, rows)
			require.NoError(t, db.Raw("SELECT count(*) FROM cancelled_product_orders WHERE product_order_id = ?", po).Scan(&rows).Error)
			assert.Zero(t, rows)

			release()
			require.NoError(t, <-done)
			require.NoError(t, <-done)
			assert.Equal(t, domain.StateTerminated, stateOf(t, repo, s.ID))
		})
	}
}

func TestTerminateForProductOrder_Failures(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"set_config", "raw", "set_config"},
		{"lock", "raw", "pg_advisory_xact_lock"},
		{"remember", "raw", "cancelled_product_orders"},
		{"update", "raw", "UPDATE services"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, tc.kind, tc.needle)
			_, err := repository.NewRepository(db, testKeys).TerminateForProductOrder(context.Background(), uuid.NewString(), t0)
			assert.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "terminate services")
		})
	}
}

func TestCreateServices_FailuresAroundTheCancelCheck(t *testing.T) {
	for _, tc := range []struct{ name, needle string }{
		{"product order lock", "pg_advisory_xact_lock(hashtext("},
		{"terminate the late services", "cancelled_product_orders"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, "raw", tc.needle)
			err := repository.NewRepository(db, testKeys).CreateServices(context.Background(), []domain.Service{newService(uuid.NewString(), "i", "c", "active", t0)})
			assert.ErrorIs(t, err, errInjected)
		})
	}
}

// A termination moves the named service items of the product order and nothing else; a redelivery
// moves nothing, and it is audited with the acting user.
func TestTerminateServices_EndsOnlyTheNamedItemsOnce(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	po, other := uuid.NewString(), uuid.NewString()
	cfs, rfs, keep := newService(uuid.NewString(), "i1.1", "c", domain.StateActive, t0), newService(uuid.NewString(), "i1.2", "c", domain.StateActive, t0), newService(uuid.NewString(), "i2.1", "c", domain.StateActive, t0)
	cfs.ProductOrderID, rfs.ProductOrderID, keep.ProductOrderID = po, po, po
	foreign := newService(uuid.NewString(), "i1.1", "c", domain.StateActive, t0)
	foreign.ProductOrderID = other
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{cfs, rfs, keep, foreign}))
	targets := []domain.Target{{ProductOrderID: po, ServiceOrderItemID: "i1.1"}, {ProductOrderID: po, ServiceOrderItemID: "i1.2"}}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")

	n, err := repo.TerminateServices(ctx, targets, t0.Add(time.Hour))

	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, domain.StateTerminated, stateOf(t, repo, cfs.ID))
	assert.Equal(t, domain.StateTerminated, stateOf(t, repo, rfs.ID))
	assert.Equal(t, domain.StateActive, stateOf(t, repo, keep.ID), "another item of the same product order stays")
	assert.Equal(t, domain.StateActive, stateOf(t, repo, foreign.ID), "the same item id of another order stays")
	var user string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE action = 'I' AND table_name = 'terminated_service_items' AND new_data->>'service_order_item_id' = 'i1.1' AND new_data->>'product_order_id' = ?`, po).Scan(&user).Error)
	assert.Equal(t, "bob", user, "the remembered termination is audited")

	n, err = repo.TerminateServices(context.Background(), targets, t0.Add(2*time.Hour))
	require.NoError(t, err)
	assert.Zero(t, n, "a redelivery terminates nothing")
}

// The termination of an item whose service does not exist yet (the completed event of its service
// order is handled afterwards) is remembered: the service is created terminated.
func TestCreateServices_AfterTheTerminationIsBornTerminated(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	po := uuid.NewString()
	n, err := repo.TerminateServices(context.Background(), []domain.Target{{ProductOrderID: po, ServiceOrderItemID: "i1.1"}}, t0)
	require.NoError(t, err)
	assert.Zero(t, n)

	ended := newService(uuid.NewString(), "i1.1", "c", domain.StateActive, t0.Add(time.Minute))
	live := newService(uuid.NewString(), "i2.1", "c", domain.StateActive, t0.Add(time.Minute))
	ended.ProductOrderID, live.ProductOrderID = po, po
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{ended, live}))

	assert.Equal(t, domain.StateTerminated, stateOf(t, repo, ended.ID))
	assert.Equal(t, domain.StateActive, stateOf(t, repo, live.ID), "only the terminated item")
}

func TestTerminateServices_Failures(t *testing.T) {
	for _, tc := range []struct{ name, needle string }{
		{"set_config", "set_config"},
		{"product order lock", "pg_advisory_xact_lock(hashtext("},
		{"remember", "terminated_service_items"},
		{"update", "UPDATE services"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, "raw", tc.needle)
			_, err := repository.NewRepository(db, testKeys).TerminateServices(context.Background(),
				[]domain.Target{{ProductOrderID: uuid.NewString(), ServiceOrderItemID: "i"}}, t0)
			assert.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "terminate services")
		})
	}
}

func TestTerminateServices_TakesTheLocksOfSeveralProductOrdersInOrder(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	a, b := uuid.NewString(), uuid.NewString()

	_, err := repo.TerminateServices(context.Background(), []domain.Target{
		{ProductOrderID: b, ServiceOrderItemID: "i1"}, {ProductOrderID: a, ServiceOrderItemID: "i1"}, {ProductOrderID: b, ServiceOrderItemID: "i2"}}, t0)

	assert.NoError(t, err)
}
