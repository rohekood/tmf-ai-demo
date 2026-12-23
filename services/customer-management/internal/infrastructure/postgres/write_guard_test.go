package postgres

import (
	"context"
	"testing"

	"tmf/pkg/writeguard"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GAP-016 follow-up: every table but outbox_events has the audit trigger and only
// TransactionManager.RunInTransaction sets the audit user, so a write made on the bare connection
// is audited as the database login. Two guards pin that writes happen under it: a runtime one
// (WriteTx refuses a context without a transaction, driven below through every write method) and
// a source scan (no write is issued on a handle from GetTx or on a db field, which would bypass
// WriteTx).

func TestWriteTx_RefusesABareContextAndReturnsTheContextTransaction(t *testing.T) {
	_, err := WriteTx(context.Background())
	assert.ErrorIs(t, err, ErrNoTransaction)

	db, _ := setupTestDB(t)
	require.NoError(t, NewTransactionManager(db).RunInTransaction(context.Background(), func(ctx context.Context) error {
		tx, err := WriteTx(ctx)
		require.NoError(t, err)
		assert.Same(t, ctx.Value(txKey{}), tx)
		return nil
	}))

	var nilTx *struct{}
	_, err = WriteTx(context.WithValue(context.Background(), txKey{}, nilTx))
	assert.ErrorIs(t, err, ErrNoTransaction, "a context value of the wrong type is no transaction")
}

// Every repository write, called with a context that has no transaction, fails with
// ErrNoTransaction and leaves no row behind (and so no audit row with the wrong user).
const bareEvent = "5c1f0a1e-9d0b-4a53-8d62-3a6d0f4e7b11"

func TestWrites_OutsideRunFailAndWriteNothing(t *testing.T) {
	db, _ := setupTestDB(t)
	repo, outbox := NewCustomerRepository(db), NewOutboxRepository(db)
	ctx := context.Background()

	seeded := fullCustomer()
	require.NoError(t, NewTransactionManager(db).RunInTransaction(ctx, func(ctx context.Context) error {
		return repo.CreateCustomer(ctx, seeded)
	}))

	writes := map[string]func() error{
		"create customer": func() error {
			return repo.CreateCustomer(ctx, &domain.Customer{ID: "bare-new", Status: domain.CustomerStatusActive, PartyID: "p"})
		},
		"patch scalar": func() error { return repo.PatchCustomer(ctx, seeded.ID, map[string]any{"name": "renamed"}) },
		"patch accounts": func() error {
			return repo.PatchCustomer(ctx, seeded.ID, map[string]any{"accounts": []domain.CustomerAccount{}})
		},
		"delete customer": func() error { return repo.DeleteCustomer(ctx, seeded.ID) },
		"add interaction": func() error {
			return repo.AddInteraction(ctx, &domain.CustomerInteraction{CustomerID: seeded.ID, Channel: "Web"})
		},
		"outbox event": func() error {
			return outbox.Save(ctx, &domain.OutboxEvent{ID: bareEvent, RoutingKey: "k", Payload: []byte(`{}`)})
		},
	}
	for name, write := range writes {
		assert.ErrorIs(t, write(), ErrNoTransaction, name)
	}

	var n int64
	require.NoError(t, db.Table("outbox_events").Where("id = ?", bareEvent).Count(&n).Error)
	assert.Zero(t, n, "no outbox event may have been stored")
	require.NoError(t, db.Table("customers").Where("id = ? OR name = ?", "bare-new", "renamed").Count(&n).Error)
	assert.Zero(t, n, "no create or update may have reached customers")
	require.NoError(t, db.Table("customers").Where("id = ?", seeded.ID).Count(&n).Error)
	assert.EqualValues(t, 1, n, "the delete must not have run")
	require.NoError(t, db.Table("customer_accounts").Where("customer_id = ?", seeded.ID).Count(&n).Error)
	assert.EqualValues(t, 1, n, "the association replace must not have run")
	require.NoError(t, db.Table("customer_interactions").Count(&n).Error)
	assert.EqualValues(t, 1, n, "no interaction beyond the seeded one")
}

// Relay owns its transaction by design (outbox_events has no audit trigger), so it is the one
// repository method that opens its own; the scan reports a write on any handle it did not get
// from a closure parameter.
var writeGuardConfig = writeguard.Config{
	WriteMethods:      []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:         []string{"GetTx"},
	BareFields:        []string{"db"},
	FlagBareArguments: true,
	// A helper that returns a handle from GetTx or db would hide a bad write behind its own result
	// (helper(ctx).Create), which the scan cannot follow, so no function may return one.
	FlagBareReturns: true,
	// RunInTransaction and Relay return the error of db.Transaction, not a handle.
	ResultMethods: []string{"Transaction"},
	// GetCustomer and SearchCustomers read through GetTx and hand the handle to their query
	// builders; they are reads.
	ExemptFuncs: []string{"GetCustomer", "SearchCustomers"},
}

func TestRepositoriesNeverWriteOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".")
	require.NoError(t, err)
	assert.Empty(t, found,
		"these files write on a handle from GetTx or on db directly: use WriteTx so the write only happens under TransactionManager.RunInTransaction")
}

// A transaction that carries no user is attributed to the service's system user, not to the
// database login the audit trigger would otherwise fall back to.
func TestRunInTransaction_AttributesAUserlessTransactionToTheSystemUser(t *testing.T) {
	db, _ := setupTestDB(t)
	tm := NewTransactionManager(db)
	setting := func(ctx context.Context) (v string) {
		require.NoError(t, GetTx(ctx, db).Raw(`SELECT current_setting('app.current_user', true)`).Scan(&v).Error)
		return v
	}
	for name, ctx := range map[string]context.Context{
		"no user":    context.Background(),
		"empty user": context.WithValue(context.Background(), domain.UserContextKey, ""),
	} {
		require.NoError(t, tm.RunInTransaction(ctx, func(ctx context.Context) error {
			assert.Equal(t, "system.customer-management", setting(ctx), name)
			return nil
		}))
	}
	assert.Equal(t, "system.customer-management", SystemUser)
}

// Pins that this service's scan configuration reports a helper returning a GetTx handle
// (FlagBareReturns): turning the option off would leave the guard silently weaker.
func TestWriteGuardConfig_ReportsABareHandleReturnedFromAHelper(t *testing.T) {
	const helper = `package p
func writer(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func f(ctx context.Context) { writer(ctx).Create(m) }`
	found, err := writeguard.BareWrites("helper.go", helper, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a helper returning a GetTx handle must be reported")
}
