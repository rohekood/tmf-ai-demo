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
	repo := repository.NewRepository(setupDB(t))
	s := newService(uuid.NewString(), "i1", "cust-"+uuid.NewString(), domain.StateActive, t0)
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s}))

	got, err := repo.GetService(context.Background(), s.ID)
	require.NoError(t, err)
	s.CreatedAt = got.CreatedAt
	assert.Equal(t, s, got)
	assert.WithinDuration(t, t0, got.CreatedAt, time.Second)
}

func TestCreateServices_NothingToStore(t *testing.T) {
	assert.NoError(t, repository.NewRepository(setupDB(t)).CreateServices(context.Background(), nil))
}

// A redelivered event builds new service ids for the same service order items: nothing may be
// stored twice, and another service order's item with the same id is a different service.
func TestCreateServices_IsIdempotentPerServiceOrderItem(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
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
	repo := repository.NewRepository(db)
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
		err := repository.NewRepository(db).CreateServices(context.Background(), []domain.Service{newService(uuid.NewString(), "i", "c", "active", t0)})
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("insert", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "services")
		err := repository.NewRepository(db).CreateServices(context.Background(), []domain.Service{newService(uuid.NewString(), "i", "c", "active", t0)})
		assert.ErrorIs(t, err, errInjected)
	})
}

func TestGetService(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)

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
	repo := repository.NewRepository(setupDB(t))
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
	repo := repository.NewRepository(setupDB(t))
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
	_, _, err := repository.NewRepository(db).ListServices(context.Background(), domain.Filter{}, 0, 10)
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
	_, _, err := repository.NewRepository(db).ListServices(context.Background(), domain.Filter{}, 0, 10)
	assert.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "list services")
}
