package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/agreement/internal/adapter/repository"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"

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

func newAgreement(orderID, customer string, at time.Time) domain.Agreement {
	return domain.Agreement{
		ID: uuid.NewString(), OrderID: orderID, SagaID: uuid.NewString(), CustomerID: customer,
		Name: "Customer agreement for order " + orderID, Type: domain.TypeCustomer, Version: 1,
		Items: []domain.Item{{ID: "i1", OfferingID: "off-1"}, {ID: "i2", OfferingID: "off-2"}},
		Terms: domain.StandardTerms(), ValidFrom: at, ValidUntil: at.Add(24 * time.Hour),
		SignatureState: domain.SignatureAwaiting, CreatedAt: at, UpdatedAt: at,
	}
}

func TestCreateAgreement_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	a := newAgreement(uuid.NewString(), "cust-"+uuid.NewString(), t0)

	require.NoError(t, repo.CreateAgreement(context.Background(), a))

	got, err := repo.GetAgreement(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, a, got)
}

// A redelivered event builds a new agreement id for the same order: nothing may be stored twice.
func TestCreateAgreement_IsIdempotentPerOrder(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	orderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
	first, again := newAgreement(orderID, customer, t0), newAgreement(orderID, customer, t0)

	require.NoError(t, repo.CreateAgreement(context.Background(), first))
	require.NoError(t, repo.CreateAgreement(context.Background(), again))

	got, err := repo.ListAgreements(context.Background(), ports.Filter{CustomerID: customer}, 0, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, first.ID, got[0].ID, "the first delivery's agreement is kept")
}

func TestCreateAgreement_AuditsTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	a := newAgreement(uuid.NewString(), "c", t0)

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repo.CreateAgreement(ctx, a))
	a2 := newAgreement(uuid.NewString(), "c", t0)
	require.NoError(t, repo.CreateAgreement(context.Background(), a2))

	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", a.ID).Scan(&user).Error)
	assert.Equal(t, "alice", user)
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", a2.ID).Scan(&user).Error)
	assert.Equal(t, "system.agreement", user)
}

func TestCreateAgreement_Failures(t *testing.T) {
	t.Run("set_config", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		err := repository.NewRepository(db).CreateAgreement(context.Background(), newAgreement(uuid.NewString(), "c", t0))
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("insert", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "agreements")
		err := repository.NewRepository(db).CreateAgreement(context.Background(), newAgreement(uuid.NewString(), "c", t0))
		assert.ErrorIs(t, err, errInjected)
	})
}

func TestGetAgreement(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)

	_, err := repo.GetAgreement(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	failWhen(t, db, "query", "agreements")
	_, err = repo.GetAgreement(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

// A row whose JSON columns are not what the service writes (edited by hand) is an error, not a
// silently empty agreement.
func TestReadingARowWithUnreadableJSONFails(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	for _, column := range []string{"items", "terms"} {
		a := newAgreement(uuid.NewString(), "cust-"+uuid.NewString(), t0)
		require.NoError(t, repo.CreateAgreement(context.Background(), a))
		require.NoError(t, db.Exec("UPDATE agreements SET "+column+" = '{}' WHERE id = ?", a.ID).Error)
		// The database is shared by the tests of the package: no unreadable row may outlive this one.
		t.Cleanup(func() { _ = db.Exec("DELETE FROM agreements WHERE id = ?", a.ID).Error })

		_, err := repo.GetAgreement(context.Background(), a.ID)
		require.Error(t, err, column)
		assert.Contains(t, err.Error(), column)

		_, err = repo.ListAgreements(context.Background(), ports.Filter{CustomerID: a.CustomerID}, 0, 10)
		require.Error(t, err, column)
	}
}

func TestListAgreements_FiltersNewestFirstAndPages(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	mine, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	old := newAgreement(uuid.NewString(), mine, t0)
	mid := newAgreement(uuid.NewString(), mine, t0.Add(time.Hour))
	recent := newAgreement(uuid.NewString(), mine, t0.Add(2*time.Hour))
	foreign := newAgreement(uuid.NewString(), other, t0)
	for _, a := range []domain.Agreement{old, recent, mid, foreign} {
		require.NoError(t, repo.CreateAgreement(context.Background(), a))
	}

	got, err := repo.ListAgreements(context.Background(), ports.Filter{CustomerID: mine}, 0, 10)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, []string{recent.ID, mid.ID, old.ID}, []string{got[0].ID, got[1].ID, got[2].ID})

	got, err = repo.ListAgreements(context.Background(), ports.Filter{CustomerID: mine}, 1, 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, mid.ID, got[0].ID)

	got, err = repo.ListAgreements(context.Background(), ports.Filter{OrderID: foreign.OrderID}, 0, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, foreign.ID, got[0].ID, "the order filter finds the order's agreement")

	got, err = repo.ListAgreements(context.Background(), ports.Filter{CustomerID: other, OrderID: old.OrderID}, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, got, "the filters combine")

	all, err := repo.ListAgreements(context.Background(), ports.Filter{}, 0, 500)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(all), 4, "no filter lists everybody's agreements")
}

func TestListAgreements_Failure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "query", "agreements")
	_, err := repository.NewRepository(db).ListAgreements(context.Background(), ports.Filter{}, 0, 10)
	assert.ErrorIs(t, err, errInjected)
}

func TestSaveSignature(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	a := newAgreement(uuid.NewString(), "c", t0)
	require.NoError(t, repo.CreateAgreement(ctx, a))
	signedAt := t0.Add(time.Hour)
	signed := a
	signed.SignatureState, signed.SignatureRepresentation, signed.SignedAt, signed.UpdatedAt =
		domain.SignatureSigned, domain.RepresentationWritten, &signedAt, signedAt

	require.NoError(t, repo.SaveSignature(ctx, signed, domain.SignatureAwaiting))

	got, err := repo.GetAgreement(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, signed, got)
	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE action = 'U' AND new_data->>'id' = ?", a.ID).Scan(&user).Error)
	assert.Equal(t, "bob", user, "the answer is audited as the acting user")

	declined := signed
	declined.SignatureState = domain.SignatureDeclined
	err = repo.SaveSignature(ctx, declined, domain.SignatureAwaiting)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "the stored state is no longer the one the answer was made against")
	got, err = repo.GetAgreement(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.SignatureSigned, got.SignatureState)
}

func TestSaveSignature_Failure(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	a := newAgreement(uuid.NewString(), "c", t0)
	require.NoError(t, repo.CreateAgreement(context.Background(), a))
	fn := func(tx *gorm.DB) { _ = tx.AddError(errInjected) }
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fail:update", fn))

	err := repo.SaveSignature(context.Background(), a, domain.SignatureAwaiting)

	assert.ErrorIs(t, err, errInjected)
}

func TestPendingOrders_RecordListAndForget(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	require.NoError(t, db.Exec("DELETE FROM pending_orders").Error)
	first, second := uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.AddPendingOrder(ctx, first, "saga-1", "om down"))
	require.NoError(t, repo.AddPendingOrder(ctx, second, "saga-2", "om down"))
	require.NoError(t, repo.AddPendingOrder(ctx, first, "saga-1", "still down"), "recording again refreshes the error")

	got, err := repo.ListPendingOrders(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, second, got[0].OrderID, "least recently attempted first: the refreshed row moves back")
	assert.Equal(t, first, got[1].OrderID)
	assert.Equal(t, "still down", got[1].LastError)
	assert.Equal(t, "saga-1", got[1].SagaID)
	assert.False(t, got[1].CreatedAt.IsZero())
	assert.True(t, got[1].CreatedAt.Before(got[0].CreatedAt) || got[1].CreatedAt.Equal(got[0].CreatedAt), "created_at keeps the first failure")

	limited, err := repo.ListPendingOrders(ctx, 1)
	require.NoError(t, err)
	assert.Len(t, limited, 1)

	require.NoError(t, repo.DeletePendingOrder(ctx, first))
	require.NoError(t, repo.DeletePendingOrder(ctx, first), "forgetting an unknown order is a no-op")
	got, err = repo.ListPendingOrders(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, second, got[0].OrderID)
}

func TestPendingOrders_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("add", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "pending_orders")
		assert.ErrorIs(t, repository.NewRepository(db).AddPendingOrder(ctx, uuid.NewString(), "s", "c"), errInjected)
	})
	t.Run("list", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "pending_orders")
		_, err := repository.NewRepository(db).ListPendingOrders(ctx, 1)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("delete", func(t *testing.T) {
		db := setupDB(t)
		fn := func(tx *gorm.DB) { _ = tx.AddError(errInjected) }
		require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fail:delete", fn))
		assert.ErrorIs(t, repository.NewRepository(db).DeletePendingOrder(ctx, uuid.NewString()), errInjected)
	})
}
