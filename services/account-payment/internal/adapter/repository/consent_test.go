package repository_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/adapter/repository"
	"tmf/services/account-payment/internal/core/domain"
)

func newConsent(accountID, method, version, order string, at time.Time) domain.Consent {
	return domain.NewConsent(uuid.NewString(), accountID, domain.ConsentRequest{
		PaymentMethodRef: method, TextVersion: version, Channel: domain.ChannelWeb, OrderID: order}, at)
}

func TestConsentRoundTripAndWithdrawal(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	c := newConsent(a.ID, "tok-1", "recurring-charge-v1", "order-1", t0)

	stored, created, err := repo.SaveConsent(ctx, c)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, c, stored)
	got, err := repo.GetConsent(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, c, got, "what is written is what is read, the time included")
	assert.True(t, got.Active())

	changed, err := repo.WithdrawConsent(ctx, c.ID, t0.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, changed)
	got, err = repo.GetConsent(ctx, c.ID)
	require.NoError(t, err)
	assert.False(t, got.Active())
	assert.Equal(t, t0.Add(time.Hour), got.WithdrawnAt)

	changed, err = repo.WithdrawConsent(ctx, c.ID, t0.Add(2*time.Hour))
	require.NoError(t, err)
	assert.False(t, changed, "a second withdrawal changes nothing")
	got, _ = repo.GetConsent(ctx, c.ID)
	assert.Equal(t, t0.Add(time.Hour), got.WithdrawnAt, "the first withdrawal's time stands")

	changed, err = repo.WithdrawConsent(ctx, uuid.NewString(), t0)
	require.NoError(t, err)
	assert.False(t, changed)
	_, err = repo.GetConsent(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestSaveConsentRepeatedReturnsTheStandingOne(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	first, _, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "order-1", t0))
	require.NoError(t, err)

	again, created, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "order-1", t0.Add(time.Hour)))
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first, again, "the first agreement's time stands")

	for name, other := range map[string]domain.Consent{
		"another method":  newConsent(a.ID, "tok-2", "v1", "order-1", t0),
		"another version": newConsent(a.ID, "tok-1", "v2", "order-1", t0),
		"another order":   newConsent(a.ID, "tok-1", "v1", "order-2", t0),
		"no order":        newConsent(a.ID, "tok-1", "v1", "", t0),
	} {
		_, created, err := repo.SaveConsent(ctx, other)
		require.NoError(t, err, name)
		assert.True(t, created, name)
	}

	_, err = repo.WithdrawConsent(ctx, first.ID, t0.Add(time.Hour))
	require.NoError(t, err)
	renewed, created, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "order-1", t0.Add(2*time.Hour)))
	require.NoError(t, err)
	assert.True(t, created, "after a withdrawal the customer can agree again: a new consent, the old one kept")
	assert.NotEqual(t, first.ID, renewed.ID)
}

func TestConcurrentSaveOfOneConsentStoresOne(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	var wg sync.WaitGroup
	created := make(chan bool, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, c, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "order-1", t0))
			assert.NoError(t, err)
			created <- c
		}()
	}
	wg.Wait()
	close(created)
	n := 0
	for c := range created {
		if c {
			n++
		}
	}
	assert.Equal(t, 1, n)
	var rows int64
	require.NoError(t, db.Model(&repository.ConsentTable{}).Where("account_id = ?", a.ID).Count(&rows).Error)
	assert.EqualValues(t, 1, rows)
}

func TestSaveConsentForAnUnknownAccountFails(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	_, _, err := repo.SaveConsent(context.Background(), newConsent(uuid.NewString(), "tok-1", "v1", "", t0))
	assert.Error(t, err)
}

func TestTheConsentTableRefusesAnUnknownChannel(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	c := newConsent(a.ID, "tok-1", "v1", "", t0)
	c.Channel = "post"
	_, _, err := repo.SaveConsent(ctx, c)
	assert.Error(t, err)
}

func TestListConsentsNewestFirstWithFilterAndPaging(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a, b := newAccount(t, t0), newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	require.NoError(t, repo.CreateAccount(ctx, b))
	var ids []string
	for i := range 3 {
		c, _, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", string(rune('a'+i)), t0.Add(time.Duration(i)*time.Hour)))
		require.NoError(t, err)
		ids = append(ids, c.ID)
	}
	_, _, err := repo.SaveConsent(ctx, newConsent(b.ID, "tok-9", "v1", "", t0))
	require.NoError(t, err)

	mine, err := repo.ListConsents(ctx, a.ID, 0, 10)
	require.NoError(t, err)
	require.Len(t, mine, 3)
	assert.Equal(t, []string{ids[2], ids[1], ids[0]}, []string{mine[0].ID, mine[1].ID, mine[2].ID})
	page, err := repo.ListConsents(ctx, a.ID, 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, ids[1], page[0].ID)
	all, err := repo.ListConsents(ctx, "", 0, 100)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(all), 4)
}

func TestConsentsForReadsOneMethodOfOneAccount(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a, b := newAccount(t, t0), newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	require.NoError(t, repo.CreateAccount(ctx, b))
	for _, c := range []domain.Consent{newConsent(a.ID, "tok-1", "v1", "", t0), newConsent(a.ID, "tok-2", "v1", "", t0), newConsent(b.ID, "tok-1", "v1", "", t0)} {
		_, _, err := repo.SaveConsent(ctx, c)
		require.NoError(t, err)
	}
	got, err := repo.ConsentsFor(ctx, a.ID, "tok-1")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, a.ID, got[0].AccountID)
	assert.Equal(t, "tok-1", got[0].PaymentMethodRef)
	none, err := repo.ConsentsFor(ctx, a.ID, "tok-none")
	require.NoError(t, err)
	assert.Empty(t, none)
}

// A withdrawal waits for a charge that has read the consent, and a charge that starts after the
// withdrawal commits sees it: no charge crosses a withdrawal.
func TestWithdrawalWaitsForAnInFlightCharge(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	c, _, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "", t0))
	require.NoError(t, err)

	read := make(chan struct{})
	release := make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- repo.WithPaymentLock(ctx, a.ID, "bill-x", func(ctx context.Context) error {
			got, err := repo.ConsentsFor(ctx, a.ID, "tok-1")
			if err == nil && (len(got) != 1 || !got[0].Active()) {
				err = errInjected
			}
			close(read)
			<-release
			return err
		})
	}()
	<-read

	withdrawn := make(chan error, 1)
	go func() {
		_, err := repo.WithdrawConsent(ctx, c.ID, t0.Add(time.Hour))
		withdrawn <- err
	}()
	select {
	case err := <-withdrawn:
		t.Fatalf("the withdrawal did not wait for the charge (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-holder)
	require.NoError(t, <-withdrawn)

	require.NoError(t, repo.WithPaymentLock(ctx, a.ID, "bill-y", func(ctx context.Context) error {
		got, err := repo.ConsentsFor(ctx, a.ID, "tok-1")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.False(t, got[0].Active())
		return nil
	}))
}

func TestConsentWritesAreAuditedAsTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(context.Background(), a))
	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	c, _, err := repo.SaveConsent(alice, newConsent(a.ID, "tok-1", "v1", "", t0))
	require.NoError(t, err)
	bob := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	_, err = repo.WithdrawConsent(bob, c.ID, t0.Add(time.Hour))
	require.NoError(t, err)

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'recurring_payment_consents'
		AND coalesce(new_data, original_data)->>'id' = ? ORDER BY action_tstamp_clk`, c.ID).Scan(&users).Error)
	assert.Equal(t, []string{"alice", "bob"}, users, "who recorded and who withdrew")
}

func TestConsentDatabaseFailuresAreReported(t *testing.T) {
	const table = "recurring_payment_consents"
	prepare := func(t *testing.T) (context.Context, *gorm.DB, domain.Account, domain.Consent) {
		db := setupDB(t)
		repo := repository.NewRepository(db)
		a := newAccount(t, t0)
		require.NoError(t, repo.CreateAccount(context.Background(), a))
		c, _, err := repo.SaveConsent(context.Background(), newConsent(a.ID, "tok-1", "v1", "o", t0))
		require.NoError(t, err)
		return context.Background(), db, a, c
	}
	t.Run("save", func(t *testing.T) {
		ctx, db, a, _ := prepare(t)
		failWhen(t, db, "create", table)
		_, _, err := repository.NewRepository(db).SaveConsent(ctx, newConsent(a.ID, "tok-2", "v1", "", t0))
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("read back the standing consent", func(t *testing.T) {
		ctx, db, a, _ := prepare(t)
		failWhen(t, db, "query", table)
		_, _, err := repository.NewRepository(db).SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "o", t0))
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("get", func(t *testing.T) {
		ctx, db, _, c := prepare(t)
		failWhen(t, db, "query", table)
		_, err := repository.NewRepository(db).GetConsent(ctx, c.ID)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("list", func(t *testing.T) {
		ctx, db, a, _ := prepare(t)
		failWhen(t, db, "query", table)
		_, err := repository.NewRepository(db).ListConsents(ctx, a.ID, 0, 10)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("read for a charge", func(t *testing.T) {
		ctx, db, a, _ := prepare(t)
		failWhen(t, db, "query", table)
		_, err := repository.NewRepository(db).ConsentsFor(ctx, a.ID, "tok-1")
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("withdraw", func(t *testing.T) {
		ctx, db, _, c := prepare(t)
		failWhen(t, db, "update", table)
		_, err := repository.NewRepository(db).WithdrawConsent(ctx, c.ID, t0)
		assert.ErrorIs(t, err, errInjected)
	})
}

// withdrawStandingBeforeReadBack withdraws every standing consent right before the read-back of the
// standing one (the first `times` reads): the race of a withdrawal between SaveConsent's insert and
// its read. With reinsert it also puts a standing consent back before each insert, so the insert
// conflicts again on the next attempt.
func withdrawStandingBeforeReadBack(t *testing.T, db *gorm.DB, times int, reinsert *domain.Consent) {
	t.Helper()
	var reads int
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("race:withdraw", func(tx *gorm.DB) {
		if tx.Statement.Table != "recurring_payment_consents" || reads >= times {
			return
		}
		reads++
		_ = tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE recurring_payment_consents SET withdrawn_at = now() WHERE withdrawn_at IS NULL").Error
	}))
	if reinsert == nil {
		return
	}
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("race:reinsert", func(tx *gorm.DB) {
		c := *reinsert
		row := repository.ConsentTable{ID: uuid.NewString(), AccountID: c.AccountID, PaymentMethodRef: c.PaymentMethodRef, TextVersion: c.TextVersion,
			Channel: c.Channel, OrderID: c.OrderID, GivenAt: c.GivenAt, CreatedAt: c.GivenAt, UpdatedAt: c.GivenAt}
		if row.ID == tx.Statement.Dest.(*repository.ConsentTable).ID {
			return
		}
		_ = tx.Session(&gorm.Session{NewDB: true}).Exec(`INSERT INTO recurring_payment_consents
			(id, account_id, payment_method_ref, text_version, channel, order_id, given_at, created_at, updated_at)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM recurring_payment_consents
			WHERE account_id = ? AND payment_method_ref = ? AND text_version = ? AND order_id = ? AND withdrawn_at IS NULL)`,
			row.ID, row.AccountID, row.PaymentMethodRef, row.TextVersion, row.Channel, row.OrderID, row.GivenAt, row.CreatedAt, row.UpdatedAt,
			row.AccountID, row.PaymentMethodRef, row.TextVersion, row.OrderID).Error
	}))
}

func TestSaveConsentRecordsAgainWhenTheStandingOneIsWithdrawnBeforeTheReadBack(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	first, _, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "o", t0))
	require.NoError(t, err)
	withdrawStandingBeforeReadBack(t, db, 1, nil)

	again := newConsent(a.ID, "tok-1", "v1", "o", t0.Add(time.Hour))
	stored, created, err := repo.SaveConsent(ctx, again)
	require.NoError(t, err, "a withdrawal between the insert and the read is a retry, not an error")
	assert.True(t, created)
	assert.Equal(t, again.ID, stored.ID)
	assert.NotEqual(t, first.ID, stored.ID)
}

func TestSaveConsentThatKeepsVanishingIsAConsentChangedNotAnInternalError(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	a := newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, a))
	first, _, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "o", t0))
	require.NoError(t, err)
	withdrawStandingBeforeReadBack(t, db, 5, &first)

	_, created, err := repo.SaveConsent(ctx, newConsent(a.ID, "tok-1", "v1", "o", t0.Add(time.Hour)))
	assert.ErrorIs(t, err, domain.ErrConsentChanged)
	assert.False(t, created)
}

func TestHasPaymentMethodIsTheAccountsOwnNonDeclinedPayments(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	mine, other := newAccount(t, t0), newAccount(t, t0)
	require.NoError(t, repo.CreateAccount(ctx, mine))
	require.NoError(t, repo.CreateAccount(ctx, other))
	p := newPayment(mine.ID, "k1", 100, t0)
	p.PaymentMethodID = "tok-mine"
	_, _, err := repo.SavePayment(ctx, p)
	require.NoError(t, err)
	declined := newPayment(mine.ID, "k2", 100, t0)
	declined.PaymentMethodID, declined.Status = "tok-declined", domain.PaymentDeclined
	_, _, err = repo.SavePayment(ctx, declined)
	require.NoError(t, err)

	has, err := repo.HasPaymentMethod(ctx, mine.ID, "tok-mine")
	require.NoError(t, err)
	assert.True(t, has)
	has, err = repo.HasPaymentMethod(ctx, other.ID, "tok-mine")
	require.NoError(t, err)
	assert.False(t, has, "another account's method is not this account's")
	has, err = repo.HasPaymentMethod(ctx, mine.ID, "tok-declined")
	require.NoError(t, err)
	assert.False(t, has, "a declined payment proves nothing about the method")
	has, err = repo.HasPaymentMethod(ctx, mine.ID, "tok-never")
	require.NoError(t, err)
	assert.False(t, has)

	failWhen(t, db, "query", "payments")
	_, err = repo.HasPaymentMethod(ctx, mine.ID, "tok-mine")
	assert.ErrorIs(t, err, errInjected)
}
