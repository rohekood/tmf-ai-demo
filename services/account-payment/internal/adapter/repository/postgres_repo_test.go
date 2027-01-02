package repository_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/adapter/repository"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
	"tmf/services/account-payment/internal/usecase"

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
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newAccount(t *testing.T, at time.Time) domain.Account {
	t.Helper()
	a, err := domain.NewAccount("cust-"+uuid.NewString(), "", "desc", at)
	require.NoError(t, err)
	return a
}

func newPayment(accountID, key string, minor int64, at time.Time) domain.Payment {
	req := domain.CaptureRequest{
		AccountID: accountID, IdempotencyKey: key, Name: "n", Description: "d",
		PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: minor,
	}
	return domain.NewPayment(req, domain.GatewayResult{Approved: true, Reference: "ref-" + key}, at)
}

func TestAccountRoundTrip(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))

	got, err := repo.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, a, got)

	_, err = repo.GetAccount(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestRenameDerivedAccountOnlyRenamesADerivedName(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	derived := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, derived))
	chosen, err := domain.NewAccount("cust-"+uuid.NewString(), "Chosen", "", t0)
	require.NoError(t, err)
	require.NoError(t, repo.CreateAccount(ctx, chosen))
	later := t0.Add(time.Hour)

	renamed, err := repo.RenameDerivedAccount(ctx, derived.CustomerID, "Billing account of Ada", later)
	require.NoError(t, err)
	assert.True(t, renamed)
	got, _ := repo.GetAccount(ctx, derived.ID)
	assert.Equal(t, "Billing account of Ada", got.Name)
	assert.True(t, got.NameDerived, "a renamed account keeps following the customer")
	assert.Equal(t, later, got.UpdatedAt)
	assert.Equal(t, derived.CreatedAt, got.CreatedAt)

	renamed, err = repo.RenameDerivedAccount(ctx, derived.CustomerID, "Billing account of Ada", later)
	require.NoError(t, err)
	assert.False(t, renamed, "the same name is no change")

	renamed, err = repo.RenameDerivedAccount(ctx, chosen.CustomerID, "Billing account of Ada", later)
	require.NoError(t, err)
	assert.False(t, renamed, "a name a client chose is never overwritten")
	got, _ = repo.GetAccount(ctx, chosen.ID)
	assert.Equal(t, "Chosen", got.Name)

	renamed, err = repo.RenameDerivedAccount(ctx, "nobody-"+uuid.NewString(), "x", later)
	require.NoError(t, err)
	assert.False(t, renamed)
}

func TestSetAccountStateChangesOnlyTheState(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	_, _, err := repo.SavePayment(ctx, newPayment(a.ID, "k", 100, t0))
	require.NoError(t, err)

	for _, state := range []string{domain.AccountInactive, domain.AccountActive, domain.AccountClosed} {
		changed, err := repo.SetAccountState(context.WithValue(ctx, rabbitmq.ContextKeyUserID, "alice"), a.CustomerID, state, t0.Add(time.Hour))
		require.NoError(t, err)
		assert.True(t, changed, state)
		got, _ := repo.GetAccount(ctx, a.ID)
		assert.Equal(t, state, got.State)
		assert.Equal(t, a.Name, got.Name)
		changed, err = repo.SetAccountState(ctx, a.CustomerID, state, t0.Add(2*time.Hour))
		require.NoError(t, err)
		assert.False(t, changed, "already in the state")
	}
	_, err = repo.GetPaymentByKey(ctx, a.ID, "k")
	assert.NoError(t, err, "the payments stay")

	var user string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'billing_accounts' AND action = 'U' AND new_data->>'id' = ? ORDER BY action_tstamp_clk LIMIT 1`, a.ID).Scan(&user).Error)
	assert.Equal(t, "alice", user, "the update is audited as the acting user")

	changed, err := repo.SetAccountState(ctx, "nobody-"+uuid.NewString(), domain.AccountClosed, t0)
	require.NoError(t, err)
	assert.False(t, changed)
}

func TestTheStateColumnRefusesAnUnknownState(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	_, err := repo.SetAccountState(ctx, a.CustomerID, "frozen", t0)
	assert.Error(t, err)
}

func TestSecondAccountForACustomerIsRefused(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))

	again := a
	again.ID = uuid.NewString()
	assert.ErrorIs(t, repo.CreateAccount(ctx, again), domain.ErrAccountExists)
	_, err := repo.GetAccount(ctx, again.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "the refused account was not stored")
}

func TestConcurrentAccountCreationStoresOne(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	base := newAccount(t, t0)
	var wg sync.WaitGroup
	results := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := base
			a.ID = uuid.NewString()
			results <- repo.CreateAccount(context.Background(), a)
		}()
	}
	wg.Wait()
	close(results)
	created := 0
	for err := range results {
		if err == nil {
			created++
		} else {
			assert.ErrorIs(t, err, domain.ErrAccountExists)
		}
	}
	assert.Equal(t, 1, created)
}

func TestListAccountsNewestFirstWithFilterAndPaging(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	// Ten years ahead of the real clock, not of a fixed date: the rows must be newer than every row the
	// other tests of the package made, which were dated up to now, or the order would age with the calendar.
	future := time.Now().UTC().Truncate(time.Microsecond).AddDate(10, 0, 0)
	older := newAccount(t, future.Add(-time.Hour))
	newer := newAccount(t, future)
	require.NoError(t, repo.CreateAccount(ctx, older))
	require.NoError(t, repo.CreateAccount(ctx, newer))

	all, err := repo.ListAccounts(ctx, "", 0, 2)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, newer.ID, all[0].ID)
	assert.Equal(t, older.ID, all[1].ID)

	page, err := repo.ListAccounts(ctx, "", 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, older.ID, page[0].ID)

	one, err := repo.ListAccounts(ctx, older.CustomerID, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, []domain.Account{older}, one)

	none, err := repo.ListAccounts(ctx, "nobody", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestPaymentRoundTripAndLookupByKey(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))

	p := newPayment(acc.ID, "k1", 1250, t0)
	stored, created, err := repo.SavePayment(ctx, p)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, p, stored)

	got, err := repo.GetPayment(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, p, got)
	byKey, err := repo.GetPaymentByKey(ctx, acc.ID, "k1")
	require.NoError(t, err)
	assert.Equal(t, p, byKey)

	_, err = repo.GetPayment(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = repo.GetPaymentByKey(ctx, acc.ID, "other")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// The customer bill a payment pays is stored with it and read back (NULL, so empty, when it names none).
func TestPaymentKeepsTheBillItPays(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))

	p := newPayment(acc.ID, "bill-key", 1250, t0)
	p.BillID = uuid.NewString()
	_, created, err := repo.SavePayment(ctx, p)
	require.NoError(t, err)
	require.True(t, created)
	got, err := repo.GetPayment(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, p.BillID, got.BillID)

	plain := newPayment(acc.ID, "plain-key", 1250, t0)
	_, _, err = repo.SavePayment(ctx, plain)
	require.NoError(t, err)
	got, err = repo.GetPayment(ctx, plain.ID)
	require.NoError(t, err)
	assert.Empty(t, got.BillID)
}

func TestSavePaymentWithAKnownKeyReturnsTheStoredOne(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))
	first := newPayment(acc.ID, "k1", 1250, t0)
	_, _, err := repo.SavePayment(ctx, first)
	require.NoError(t, err)

	second := newPayment(acc.ID, "k1", 9999, t0.Add(time.Minute))
	stored, created, err := repo.SavePayment(ctx, second)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first, stored, "the first payment stays, the second is not stored")
	_, err = repo.GetPayment(ctx, second.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestTheSameKeyOnAnotherAccountIsStoredSeparately(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a1, a2 := newAccount(t, t0), newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a1))
	require.NoError(t, repo.CreateAccount(ctx, a2))
	_, c1, err := repo.SavePayment(ctx, newPayment(a1.ID, "k", 100, t0))
	require.NoError(t, err)
	_, c2, err := repo.SavePayment(ctx, newPayment(a2.ID, "k", 100, t0))
	require.NoError(t, err)
	assert.True(t, c1 && c2)
}

func TestConcurrentCapturesWithOneKeyStoreOnePayment(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))

	var wg sync.WaitGroup
	type result struct {
		p       domain.Payment
		created bool
		err     error
	}
	results := make(chan result, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, created, err := repo.SavePayment(ctx, newPayment(acc.ID, "race", 500, t0))
			results <- result{p, created, err}
		}()
	}
	wg.Wait()
	close(results)
	created, ids := 0, map[string]bool{}
	for r := range results {
		require.NoError(t, r.err)
		ids[r.p.ID] = true
		if r.created {
			created++
		}
	}
	assert.Equal(t, 1, created)
	assert.Len(t, ids, 1, "every caller sees the one stored payment")
}

func TestSavePaymentForAnUnknownAccountFails(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	_, _, err := repo.SavePayment(context.Background(), newPayment(uuid.NewString(), "k", 100, t0))
	assert.Error(t, err, "the foreign key refuses a payment without an account")
}

func TestListPayments(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))
	first := newPayment(acc.ID, "k1", 100, t0)
	second := newPayment(acc.ID, "k2", 200, t0.Add(time.Hour))
	for _, p := range []domain.Payment{first, second} {
		_, _, err := repo.SavePayment(ctx, p)
		require.NoError(t, err)
	}
	other := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, other))
	_, _, err := repo.SavePayment(ctx, newPayment(other.ID, "k1", 100, t0))
	require.NoError(t, err)

	got, err := repo.ListPayments(ctx, acc.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, got, 2)
	// created_at is the row's timestamp from the payment, newest first.
	assert.Equal(t, []string{second.ID, first.ID}, []string{got[0].ID, got[1].ID})

	page, err := repo.ListPayments(ctx, acc.ID, 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, first.ID, page[0].ID)

	all, err := repo.ListPayments(ctx, "", 0, 500)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(all), 3)
}

func TestWritesAreAuditedAsTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice"), acc))
	_, _, err := repo.SavePayment(context.Background(), newPayment(acc.ID, "audit", 100, t0))
	require.NoError(t, err)

	var accountUser, paymentUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'billing_accounts' AND new_data->>'id' = ?`, acc.ID).Scan(&accountUser).Error)
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'payments' AND new_data->>'idempotency_key' = 'audit' AND new_data->>'account_id' = ?`, acc.ID).Scan(&paymentUser).Error)
	assert.Equal(t, "alice", accountUser)
	assert.Equal(t, "system.account-payment", paymentUser)
}

func TestPaymentMethodOnFileIsTheLatestCapturedPaymentsMethod(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))

	_, err := repo.PaymentMethodOnFile(ctx, acc.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "no payment, no method")

	save := func(key, method string, at time.Time, approved bool) domain.Payment {
		req := domain.CaptureRequest{AccountID: acc.ID, IdempotencyKey: key, PaymentMethodID: method, Currency: "EUR", AmountMinor: 100}
		p := domain.NewPayment(req, domain.GatewayResult{Approved: approved, Reference: "ref-" + key}, at)
		_, _, err := repo.SavePayment(ctx, p)
		require.NoError(t, err)
		return p
	}
	save("declined-only", "tok-declined", t0, false)
	_, err = repo.PaymentMethodOnFile(ctx, acc.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "a declined payment says nothing of the method")

	first := save("first", "tok-1", t0.Add(time.Hour), true)
	got, err := repo.PaymentMethodOnFile(ctx, acc.ID)
	require.NoError(t, err)
	assert.Equal(t, "tok-1", got)

	save("newer-declined", "tok-bad", t0.Add(3*time.Hour), false)
	save("newer", "tok-2", t0.Add(2*time.Hour), true)
	got, err = repo.PaymentMethodOnFile(ctx, acc.ID)
	require.NoError(t, err)
	assert.Equal(t, "tok-2", got, "the latest captured payment, declined ones aside")

	// A refunded or voided payment captured money with the method, so it still counts.
	_, err = repo.RefundPayment(ctx, first.ID, "rf", t0)
	require.NoError(t, err)
	other := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, other))
	_, err = repo.PaymentMethodOnFile(ctx, other.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "another account's payments are not this account's method")
}

func TestDatabaseFailuresAreReported(t *testing.T) {
	ctx := context.Background()
	t.Run("create account", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "billing_accounts")
		err := repository.NewRepository(db).CreateAccount(ctx, newAccount(t, t0))
		require.Error(t, err)
		assert.False(t, errors.Is(err, domain.ErrAccountExists))
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("get account", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "billing_accounts")
		_, err := repository.NewRepository(db).GetAccount(ctx, uuid.NewString())
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("list accounts", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "billing_accounts")
		_, err := repository.NewRepository(db).ListAccounts(ctx, "", 0, 10)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("rename account", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "billing_accounts")
		_, err := repository.NewRepository(db).RenameDerivedAccount(ctx, "c", "n", t0)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("set account state", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "billing_accounts")
		_, err := repository.NewRepository(db).SetAccountState(ctx, "c", domain.AccountClosed, t0)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("save payment", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "payments")
		_, _, err := repository.NewRepository(db).SavePayment(ctx, newPayment(uuid.NewString(), "k", 100, t0))
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("payment lock", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "pg_advisory_xact_lock")
		ran := false
		err := repository.NewRepository(db).WithPaymentLock(ctx, "a", "k", func(context.Context) error { ran = true; return nil })
		assert.ErrorIs(t, err, errInjected)
		assert.False(t, ran)
	})
	t.Run("lock account", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "billing_accounts")
		_, err := repository.NewRepository(db).LockAccount(ctx, uuid.NewString())
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("get payment", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "payments")
		_, err := repository.NewRepository(db).GetPayment(ctx, uuid.NewString())
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("read back after a conflict", func(t *testing.T) {
		db := setupDB(t)
		repo := repository.NewRepository(db)
		acc := newAccount(t, t0)
		require.NoError(t, repo.CreateAccount(ctx, acc))
		_, _, err := repo.SavePayment(ctx, newPayment(acc.ID, "k", 100, t0))
		require.NoError(t, err)
		failWhen(t, db, "query", "payments")
		_, _, err = repo.SavePayment(ctx, newPayment(acc.ID, "k", 100, t0))
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("list payments", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "payments")
		_, err := repository.NewRepository(db).ListPayments(ctx, "", 0, 10)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("list payments by key", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "payments")
		_, err := repository.NewRepository(db).ListPaymentsByKey(ctx, "k")
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("void payment", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "payments")
		_, err := repository.NewRepository(db).VoidPayment(ctx, uuid.NewString(), t0)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("refund payment", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "payments")
		_, err := repository.NewRepository(db).RefundPayment(ctx, uuid.NewString(), "rf", t0)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("payment method on file", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "payments")
		_, err := repository.NewRepository(db).PaymentMethodOnFile(ctx, uuid.NewString())
		assert.ErrorIs(t, err, errInjected)
		assert.NotErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("record void", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "payment_voids")
		err := repository.NewRepository(db).RecordVoid(ctx, "k", "r", t0)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("is voided", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "payment_voids")
		_, err := repository.NewRepository(db).IsVoided(ctx, "k")
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("audit setup", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		err := repository.NewRepository(db).CreateAccount(ctx, newAccount(t, t0))
		assert.ErrorIs(t, err, errInjected)
	})
}

// countingGateway counts Capture calls and takes long enough that concurrent requests overlap.
type countingGateway struct{ calls atomic.Int32 }

func (g *countingGateway) Capture(context.Context, domain.CaptureRequest) (domain.GatewayResult, error) {
	g.calls.Add(1)
	time.Sleep(150 * time.Millisecond)
	return domain.GatewayResult{Approved: true, Reference: "ref"}, nil
}

func (g *countingGateway) Void(context.Context, string) error { return nil }

func (g *countingGateway) Refund(context.Context, domain.RefundRequest) (domain.RefundResult, error) {
	return domain.RefundResult{Refunded: true, Reference: "rf"}, nil
}

// Each use case below has its own repository on its own pool, as two replicas would.
func TestConcurrentSameKeyCapturesAskTheGatewayOnce(t *testing.T) {
	ctx := context.Background()
	db := setupDB(t)
	gw := &countingGateway{}
	acc := newAccount(t, t0)
	require.NoError(t, repository.NewRepository(db).CreateAccount(ctx, acc))
	req := domain.CaptureRequest{
		AccountID: acc.ID, IdempotencyKey: "same-key", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 500,
	}
	other := req
	other.AmountMinor = 600

	type result struct {
		p        domain.Payment
		replayed bool
		err      error
	}
	const n = 8
	results := make(chan result, n+1)
	var wg sync.WaitGroup
	for i := range n + 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			uc := usecase.New(repository.NewRepository(setupDB(t)), gw)
			r := req
			if i == n {
				r = other // same key, another request: judged against the winner
			}
			p, replayed, err := uc.CapturePayment(ctx, r)
			results <- result{p, replayed, err}
		}()
	}
	wg.Wait()
	close(results)

	assert.EqualValues(t, 1, gw.calls.Load(), "exactly one gateway capture")
	created, replays, reused, ids := 0, 0, 0, map[string]bool{}
	for r := range results {
		switch {
		case errors.Is(r.err, domain.ErrKeyReused):
			reused++
		case r.err != nil:
			t.Fatalf("unexpected error: %v", r.err)
		case r.replayed:
			replays++
			ids[r.p.ID] = true
		default:
			created++
			ids[r.p.ID] = true
		}
	}
	// The different request may have won the lock; then the other eight are the refused ones.
	assert.Equal(t, n+1, created+replays+reused)
	assert.Equal(t, 1, created)
	assert.Len(t, ids, 1)
}

// A burst of same-key requests larger than the pool must queue on the lock, not deadlock with the
// holder waiting for a second connection while the waiters hold all the others.
func TestSameKeyBurstLargerThanThePoolDoesNotDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db := setupDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(2)
	gw := &countingGateway{}
	repo := repository.NewRepository(db)
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))
	uc := usecase.New(repo, gw)
	req := domain.CaptureRequest{
		AccountID: acc.ID, IdempotencyKey: "burst", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 500,
	}

	const n = 6
	errs := make(chan error, n)
	for range n {
		go func() { _, _, err := uc.CapturePayment(ctx, req); errs <- err }()
	}
	for range n {
		require.NoError(t, <-errs)
	}
	assert.EqualValues(t, 1, gw.calls.Load())
}

// The saga commands hold their own lock and capture inside it; with the pool capped, more of them
// than connections (plus REST captures, plus voids) must all finish. A nested lock that opened a
// second transaction would leave every holder waiting for a connection the others hold.
func TestSagaCommandsMixedWithCapturesBeyondThePoolDoNotDeadlock(t *testing.T) {
	ctx := context.Background()
	db := setupDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	const pool = 3
	sqlDB.SetMaxOpenConns(pool)
	gw := &countingGateway{}
	repo := repository.NewRepository(db)
	uc := usecase.New(repo, gw)

	const n = pool*2 + 2
	accounts := make([]domain.Account, n)
	for i := range accounts {
		accounts[i] = newAccount(t, t0)
		require.NoError(t, repo.CreateAccount(ctx, accounts[i]))
	}

	errs := make(chan error, 3*n)
	for i := range n {
		go func() {
			res, err := uc.AuthorizeSagaPayment(ctx, domain.SagaPayment{
				SagaID: "saga-" + uuid.NewString(), CustomerID: accounts[i].CustomerID, PaymentMethodID: "pm-1",
				Currency: "EUR", AmountMinor: 700,
			})
			if err == nil && !res.Authorized {
				err = errors.New("declined: " + res.Reason)
			}
			errs <- err
		}()
		go func() {
			_, _, err := uc.CapturePayment(ctx, domain.CaptureRequest{
				AccountID: accounts[i].ID, IdempotencyKey: "rest-" + uuid.NewString(), PaymentMethodID: "pm-1",
				Currency: "EUR", AmountMinor: 300,
			})
			errs <- err
		}()
		go func() {
			_, err := uc.VoidSagaPayment(ctx, "void-"+uuid.NewString(), "timeout")
			errs <- err
		}()
	}
	deadline := time.After(30 * time.Second)
	for range 3 * n {
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-deadline:
			t.Fatal("saga commands and captures did not finish: connection pool deadlock")
		}
	}
	assert.EqualValues(t, 2*n, gw.calls.Load())
}

// A lock taken inside another lock's fn joins the outer transaction.
func TestNestedPaymentLockUsesTheOuterTransaction(t *testing.T) {
	ctx := context.Background()
	db := setupDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	repo := repository.NewRepository(db)

	nested := false
	done := make(chan error, 1)
	go func() {
		done <- repo.WithPaymentLock(ctx, "", "outer", func(ctx context.Context) error {
			return repo.WithPaymentLock(ctx, "acc", "inner", func(context.Context) error { nested = true; return nil })
		})
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("nested lock needed a second connection")
	}
	assert.True(t, nested)
}

// A failing advisory lock is reported.
func TestPaymentLockFailureIsReported(t *testing.T) {
	ctx := context.Background()
	db := setupDB(t)
	repo := repository.NewRepository(db)
	failWhen(t, db, "raw", "hashtextextended")
	err := repo.WithPaymentLock(ctx, "", "x", func(context.Context) error { return nil })
	require.ErrorIs(t, err, errInjected)
}

// The nested lock's own failure is reported by the inner call.
func TestNestedPaymentLockFailureIsReported(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	var locks atomic.Int32
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail:second-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") && locks.Add(1) == 2 {
			_ = tx.AddError(errInjected)
		}
	}))
	ran := false
	err := repo.WithPaymentLock(context.Background(), "", "outer", func(ctx context.Context) error {
		return repo.WithPaymentLock(ctx, "acc", "inner", func(context.Context) error { ran = true; return nil })
	})
	require.ErrorIs(t, err, errInjected)
	assert.False(t, ran)
}

func TestPaymentLockWaitsForTheHolderAndReleasesOnError(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := uuid.NewString()

	inside := make(chan struct{})
	release := make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- repo.WithPaymentLock(ctx, acc, "k", func(context.Context) error {
			close(inside)
			<-release
			return errInjected
		})
	}()
	<-inside

	// Another key is not blocked.
	require.NoError(t, repo.WithPaymentLock(ctx, acc, "other", func(context.Context) error { return nil }))

	// The same key waits until its context ends.
	waitCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	ran := false
	err := repo.WithPaymentLock(waitCtx, acc, "k", func(context.Context) error { ran = true; return nil })
	require.Error(t, err)
	assert.False(t, ran)

	close(release)
	assert.ErrorIs(t, <-holder, errInjected, "the holder's error is returned unchanged")
	require.NoError(t, repo.WithPaymentLock(ctx, acc, "k", func(context.Context) error { ran = true; return nil }))
	assert.True(t, ran, "the lock was released")
}

func TestClosedIsTerminalInTheDatabase(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	changed, err := repo.SetAccountState(ctx, a.CustomerID, domain.AccountClosed, t0.Add(time.Hour))
	require.NoError(t, err)
	require.True(t, changed)

	for _, late := range []string{domain.AccountActive, domain.AccountInactive} {
		changed, err = repo.SetAccountState(ctx, a.CustomerID, late, t0.Add(2*time.Hour))
		require.NoError(t, err)
		assert.False(t, changed, late)
		got, _ := repo.GetAccount(ctx, a.ID)
		assert.Equal(t, domain.AccountClosed, got.State, late)
		assert.True(t, got.UpdatedAt.Equal(t0.Add(time.Hour)), "a refused write leaves updated_at")
	}
}

func TestLockAccountReadsTheAccountAndReportsAnUnknownOne(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	require.NoError(t, repo.WithPaymentLock(ctx, a.ID, "k", func(ctx context.Context) error {
		got, err := repo.LockAccount(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, a.ID, got.ID)
		_, err = repo.LockAccount(ctx, uuid.NewString())
		assert.ErrorIs(t, err, domain.ErrNotFound)
		return nil
	}))
}

// A state change waits for a capture that holds the account's row lock, and a capture that
// starts after the change commits reads the new state: no new charge slips onto a closed account.
func TestAccountStateChangeWaitsForAnInFlightCapture(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))

	locked := make(chan struct{})
	release := make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- repo.WithPaymentLock(ctx, a.ID, "k", func(ctx context.Context) error {
			got, err := repo.LockAccount(ctx, a.ID)
			if err == nil && got.State != domain.AccountActive {
				err = errInjected
			}
			close(locked)
			<-release
			return err
		})
	}()
	<-locked

	closed := make(chan error, 1)
	go func() {
		_, err := repo.SetAccountState(ctx, a.CustomerID, domain.AccountClosed, t0.Add(time.Hour))
		closed <- err
	}()
	select {
	case err := <-closed:
		t.Fatalf("the state change did not wait for the capture (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-holder)
	require.NoError(t, <-closed)

	require.NoError(t, repo.WithPaymentLock(ctx, a.ID, "k2", func(ctx context.Context) error {
		got, err := repo.LockAccount(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, domain.AccountClosed, got.State)
		return nil
	}))
}

func TestVoidPaymentMovesADonePaymentOnce(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))
	key := "void-" + uuid.NewString()
	p := newPayment(acc.ID, key, 1250, t0)
	_, _, err := repo.SavePayment(ctx, p)
	require.NoError(t, err)
	later := t0.Add(time.Hour)

	voided, err := repo.VoidPayment(ctx, p.ID, later)
	require.NoError(t, err)
	assert.True(t, voided)
	got, err := repo.GetPayment(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.PaymentVoided, got.Status)
	assert.Equal(t, later, got.VoidedAt)
	assert.Equal(t, later, got.UpdatedAt)
	assert.True(t, p.VoidedAt.IsZero(), "a payment that was never voided has no void time")

	again, err := repo.VoidPayment(ctx, p.ID, later.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, again, "a voided payment is not voided twice")
	got, _ = repo.GetPayment(ctx, p.ID)
	assert.Equal(t, later, got.VoidedAt, "the first void time stays")

	unknown, err := repo.VoidPayment(ctx, uuid.NewString(), later)
	require.NoError(t, err)
	assert.False(t, unknown)
}

func TestVoidPaymentLeavesADeclinedPaymentAlone(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))
	req := domain.CaptureRequest{AccountID: acc.ID, IdempotencyKey: "declined-" + uuid.NewString(), PaymentMethodID: "pm", Currency: "EUR", AmountMinor: 100}
	p := domain.NewPayment(req, domain.GatewayResult{DeclineReason: "no"}, t0)
	_, _, err := repo.SavePayment(ctx, p)
	require.NoError(t, err)

	voided, err := repo.VoidPayment(ctx, p.ID, t0)
	require.NoError(t, err)
	assert.False(t, voided)
	got, _ := repo.GetPayment(ctx, p.ID)
	assert.Equal(t, domain.PaymentDeclined, got.Status)
}

func TestListPaymentsByKeyFindsEveryAccountsPaymentOldestFirst(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	key := "shared-" + uuid.NewString()
	a, b := newAccount(t, t0), newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	require.NoError(t, repo.CreateAccount(ctx, b))
	second := newPayment(b.ID, key, 200, t0.Add(time.Minute))
	first := newPayment(a.ID, key, 100, t0)
	for _, p := range []domain.Payment{second, first, newPayment(a.ID, "other-"+key, 300, t0)} {
		_, _, err := repo.SavePayment(ctx, p)
		require.NoError(t, err)
	}

	got, err := repo.ListPaymentsByKey(ctx, key)
	require.NoError(t, err)
	assert.Equal(t, []domain.Payment{first, second}, got)
	none, err := repo.ListPaymentsByKey(ctx, "nothing-"+key)
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestRecordVoidIsIdempotentAndAudited(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	key := "tomb-" + uuid.NewString()

	voided, err := repo.IsVoided(ctx, key)
	require.NoError(t, err)
	assert.False(t, voided)
	require.NoError(t, repo.RecordVoid(ctx, key, "SagaTimedOut", t0))
	require.NoError(t, repo.RecordVoid(ctx, key, "SagaTimedOut", t0.Add(time.Hour)), "recording a key again is not an error")
	voided, err = repo.IsVoided(ctx, key)
	require.NoError(t, err)
	assert.True(t, voided)

	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'payment_voids' AND new_data->>'idempotency_key' = ?`, key).Scan(&n).Error)
	assert.EqualValues(t, 1, n, "the first record is audited, the repeat writes nothing")
}

// An authorisation and the void that compensates its saga race on two replicas (the void
// overtook the authorisation, or the other way round): whatever the order, no money stays
// captured, and an authorisation that lost the race is declined.
func TestConcurrentSagaAuthorizeAndVoidNeverLeaveMoneyCaptured(t *testing.T) {
	ctx := context.Background()
	db := setupDB(t)
	customer := "cust-" + uuid.NewString()
	acc, err := domain.NewAccount(customer, "", "", t0)
	require.NoError(t, err)
	require.NoError(t, repository.NewRepository(db).CreateAccount(ctx, acc))

	const sagas = 10
	var wg sync.WaitGroup
	for i := range sagas {
		sagaID := uuid.NewString()
		wg.Add(2)
		go func() {
			defer wg.Done()
			uc := usecase.New(repository.NewRepository(setupDB(t)), &countingGateway{})
			res, err := uc.AuthorizeSagaPayment(ctx, domain.SagaPayment{
				SagaID: sagaID, CustomerID: customer, Currency: "EUR", AmountMinor: 100 + int64(i), PaymentMethodID: "pm-1",
			})
			assert.NoError(t, err)
			if !res.Authorized {
				assert.Equal(t, domain.DeclineSagaVoided, res.Reason)
			}
		}()
		go func() {
			defer wg.Done()
			uc := usecase.New(repository.NewRepository(setupDB(t)), &countingGateway{})
			_, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	repo := repository.NewRepository(db)
	payments, err := repo.ListPayments(ctx, acc.ID, 0, 100)
	require.NoError(t, err)
	for _, p := range payments {
		assert.NotEqual(t, domain.PaymentDone, p.Status, "payment %s of a voided saga is still captured", p.IdempotencyKey)
	}
}

func TestRefundPaymentMovesADonePaymentOnce(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))
	p := newPayment(acc.ID, "refund-"+uuid.NewString(), 1250, t0)
	_, _, err := repo.SavePayment(ctx, p)
	require.NoError(t, err)
	later := t0.Add(time.Hour)

	refunded, err := repo.RefundPayment(ctx, p.ID, "rf-1", later)
	require.NoError(t, err)
	assert.True(t, refunded)
	got, err := repo.GetPayment(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.PaymentRefunded, got.Status)
	assert.Equal(t, "rf-1", got.RefundReference)
	assert.Equal(t, later, got.RefundedAt)
	assert.Equal(t, later, got.UpdatedAt)
	assert.True(t, got.VoidedAt.IsZero())
	assert.True(t, p.RefundedAt.IsZero(), "a payment that was never refunded has no refund time")

	again, err := repo.RefundPayment(ctx, p.ID, "rf-2", later.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, again, "a refunded payment is not refunded twice")
	got, _ = repo.GetPayment(ctx, p.ID)
	assert.Equal(t, "rf-1", got.RefundReference, "the first refund stays")
	assert.Equal(t, later, got.RefundedAt)

	voided, err := repo.VoidPayment(ctx, p.ID, later)
	require.NoError(t, err)
	assert.False(t, voided, "a refunded payment cannot be voided")

	unknown, err := repo.RefundPayment(ctx, uuid.NewString(), "rf", later)
	require.NoError(t, err)
	assert.False(t, unknown)
}

func TestRefundPaymentLeavesDeclinedAndVoidedPaymentsAlone(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))

	req := domain.CaptureRequest{AccountID: acc.ID, IdempotencyKey: "declined-" + uuid.NewString(), PaymentMethodID: "pm", Currency: "EUR", AmountMinor: 100}
	declined := domain.NewPayment(req, domain.GatewayResult{DeclineReason: "no"}, t0)
	_, _, err := repo.SavePayment(ctx, declined)
	require.NoError(t, err)
	changed, err := repo.RefundPayment(ctx, declined.ID, "rf", t0)
	require.NoError(t, err)
	assert.False(t, changed)

	voided := newPayment(acc.ID, "voided-"+uuid.NewString(), 100, t0)
	_, _, err = repo.SavePayment(ctx, voided)
	require.NoError(t, err)
	_, err = repo.VoidPayment(ctx, voided.ID, t0)
	require.NoError(t, err)
	changed, err = repo.RefundPayment(ctx, voided.ID, "rf", t0)
	require.NoError(t, err)
	assert.False(t, changed)
	got, _ := repo.GetPayment(ctx, voided.ID)
	assert.Equal(t, domain.PaymentVoided, got.Status)
}

// outboxRows are the outbox rows with the routing key (the database is shared by the tests), oldest first.
func outboxRows(t *testing.T, db *gorm.DB, key string) []repository.OutboxEventModel {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, db.Where("routing_key = ?", key).Order("created_at, id").Find(&rows).Error)
	return rows
}

func TestSaveOutboxEventRefusesToWriteOutsideTheLockTransaction(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)

	err := repo.SaveOutboxEvent(context.Background(), "evt.payment.refunded", map[string]string{"a": "b"})

	assert.ErrorIs(t, err, ports.ErrNoTransaction)
	assert.Empty(t, outboxRows(t, db, "evt.payment.refunded.nowhere"))
}

// The event commits with the refund and rolls back with it: when the transaction aborts after both
// were written neither stays, so a notice never announces a refund that is not stored.
func TestSaveOutboxEventCommitsAndRollsBackWithTheRefund(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	acc := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, acc))
	committed := newPayment(acc.ID, "commit-"+uuid.NewString(), 1250, t0)
	aborted := newPayment(acc.ID, "abort-"+uuid.NewString(), 1250, t0)
	for _, p := range []domain.Payment{committed, aborted} {
		_, _, err := repo.SavePayment(ctx, p)
		require.NoError(t, err)
	}
	ctx = context.WithValue(context.WithValue(ctx, rabbitmq.ContextKeyUserID, "operator-7"), rabbitmq.ContextKeyCorrelationID, "corr-1")
	ctx = context.WithValue(ctx, rabbitmq.Key("Authorization"), "Bearer secret")

	refundAndAnnounce := func(p domain.Payment, key string) error {
		return repo.WithPaymentLock(ctx, acc.ID, p.IdempotencyKey, func(ctx context.Context) error {
			if _, err := repo.RefundPayment(ctx, p.ID, "rf", t0); err != nil {
				return err
			}
			return repo.SaveOutboxEvent(ctx, key, map[string]string{"paymentId": p.ID})
		})
	}
	key := "evt.refund.atomic." + uuid.NewString()
	require.NoError(t, refundAndAnnounce(committed, key))
	// A routing key over the column's 255 characters is a real database error: it aborts the
	// transaction, which takes the refund written just before it along.
	err := refundAndAnnounce(aborted, strings.Repeat("k", 300))
	require.Error(t, err)

	rows := outboxRows(t, db, key)
	require.Len(t, rows, 1)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"paymentId":"`+committed.ID+`"}`, string(rows[0].Payload))
	assert.JSONEq(t, `{"X-User-ID":"operator-7","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers),
		"the identity and the trace, never the caller's credentials")
	got, err := repo.GetPayment(context.Background(), aborted.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.PaymentDone, got.Status, "the refund of the aborted transaction is gone too")
}

func TestSaveOutboxEventWithoutIdentityStoresEmptyHeaders(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	key := "evt.bare." + uuid.NewString()
	require.NoError(t, repo.WithPaymentLock(context.Background(), "a", "k", func(ctx context.Context) error {
		return repo.SaveOutboxEvent(ctx, key, map[string]string{})
	}))
	rows := outboxRows(t, db, key)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{}`, string(rows[0].Headers))
}

func TestSaveOutboxEventReportsAFailedInsert(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	failWhen(t, db, "create", "outbox_events")

	err := repo.WithPaymentLock(context.Background(), "a", "k", func(ctx context.Context) error {
		return repo.SaveOutboxEvent(ctx, "evt.x", map[string]string{})
	})

	assert.ErrorIs(t, err, errInjected)
	assert.ErrorContains(t, err, "db save outbox event failed")
}

func TestOutboxEventModelDefaultsTheIDAndStatusOfANewRow(t *testing.T) {
	db := setupDB(t)

	row := repository.OutboxEventModel{RoutingKey: "evt.model.default", Payload: []byte(`{}`)}
	require.NoError(t, db.Create(&row).Error)
	assert.Len(t, row.ID, 36, "a generated UUID")
	assert.Equal(t, repository.StatusPending, row.Status)

	id := uuid.NewString()
	kept := repository.OutboxEventModel{ID: id, RoutingKey: "evt.model.kept", Payload: []byte(`{}`), Status: repository.StatusFailed}
	require.NoError(t, db.Create(&kept).Error)
	assert.Equal(t, id, kept.ID)
	assert.Equal(t, repository.StatusFailed, kept.Status)
	assert.Equal(t, "outbox_events", kept.TableName())

	bad := db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', 'WEIRD')`)
	assert.ErrorContains(t, bad.Error, "outbox_events_status_check")
	var audited int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'outbox_events'`).Scan(&audited).Error)
	assert.Zero(t, audited, "outbox_events carries no audit trigger")
}

// The outbox migration reverses cleanly and applies again: down drops the table (and its indexes),
// up restores it with its undelivered-rows and published-rows indexes.
func TestOutboxMigrationGoesDownAndUpAgain(t *testing.T) {
	db := setupDB(t)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", strings.TrimSpace(dbURL))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	exists := func() bool {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_indexes WHERE tablename = 'outbox_events' AND indexname IN ('idx_outbox_events_undelivered', 'idx_outbox_published')`).Scan(&n).Error)
		return n == 2
	}
	require.True(t, exists())

	// The outbox is migration 7; the erasure migrations (8 to 10) that came after it go down first.
	require.NoError(t, m.Migrate(6))
	assert.False(t, db.Migrator().HasTable("outbox_events"))
	assert.True(t, db.Migrator().HasTable("payments"), "only the outbox and what came after it go")

	require.NoError(t, m.Up())
	assert.True(t, exists())
	assert.True(t, db.Migrator().HasTable("erased_customers"))
}
