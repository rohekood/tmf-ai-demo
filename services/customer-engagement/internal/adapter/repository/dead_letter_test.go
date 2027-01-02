package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/usecase"
)

const grossItems = `[{"itemPrice":[{"priceType":"recurring","unitPrice":100,"taxRate":0.2}],"currency":"EUR"}]`

func aDeadLetter(reason string) domain.DeadLetter {
	return domain.DeadLetter{
		OrderID: uuid.NewString(), CustomerID: "c1", Items: json.RawMessage(grossItems), Reason: reason,
		Detail: "d", State: domain.DeadLetterOpen, DeadLetteredAt: t0,
	}
}

func save(t *testing.T, db *gorm.DB, repo *repository.Repo, d domain.DeadLetter) {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.SaveDeadLetter(ctx, d) }))
}

func TestSaveDeadLetter_KeepsItAndRefreshesAnOpenOne(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	d := aDeadLetter(domain.ReasonUnknownVAT)
	save(t, db, repo, d)

	got, total, err := repo.ListDeadLetters(ctx, "", "", 0, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	assert.Equal(t, d.OrderID, got[0].OrderID)
	assert.Equal(t, "c1", got[0].CustomerID)
	assert.JSONEq(t, grossItems, string(got[0].Items))
	assert.Equal(t, domain.ReasonUnknownVAT, got[0].Reason)
	assert.Equal(t, domain.DeadLetterOpen, got[0].State)
	assert.Equal(t, t0, got[0].DeadLetteredAt)
	assert.Nil(t, got[0].ReplayedAt)

	again := d
	again.Reason, again.Detail, again.DeadLetteredAt = domain.ReasonOther, "later", t0.Add(time.Hour)
	save(t, db, repo, again)
	got, total, err = repo.ListDeadLetters(ctx, "", "", 0, 10)
	require.NoError(t, err)
	require.EqualValues(t, 1, total, "one per order")
	assert.Equal(t, domain.ReasonOther, got[0].Reason)
	assert.Equal(t, "later", got[0].Detail)
	assert.Equal(t, t0.Add(time.Hour), got[0].DeadLetteredAt)

	// An accrued one is left as it is by a later dead-letter of the same order.
	require.NoError(t, db.Exec("UPDATE dead_lettered_completions SET state = 'accrued' WHERE order_id = ?", d.OrderID).Error)
	save(t, db, repo, d)
	got, _, err = repo.ListDeadLetters(ctx, "", "", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, domain.DeadLetterAccrued, got[0].State)
	assert.Equal(t, domain.ReasonOther, got[0].Reason)
}

func TestSaveDeadLetter_WithoutItemsAndOutsideATransaction(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	d := aDeadLetter(domain.ReasonOther)
	d.Items = nil
	save(t, db, repo, d)
	got, _, err := repo.ListDeadLetters(context.Background(), "", "", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, got[0].Items)

	assert.ErrorIs(t, repo.SaveDeadLetter(context.Background(), d), repository.ErrNoTransaction)
	_, err = repo.LockDeadLetter(context.Background(), d.OrderID)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.SettleDeadLetter(context.Background(), d.OrderID, "accrued", "other", "", t0), repository.ErrNoTransaction)
}

func TestListDeadLetters_FiltersPagesAndOrdersNewestFirst(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	var ids []string
	for i, reason := range []string{domain.ReasonUnknownVAT, domain.ReasonUnclassifiedCustomer, domain.ReasonUnknownVAT} {
		d := aDeadLetter(reason)
		d.DeadLetteredAt = t0.Add(time.Duration(i) * time.Minute)
		ids = append(ids, d.OrderID)
		save(t, db, repo, d)
	}
	require.NoError(t, db.Exec("UPDATE dead_lettered_completions SET state = 'accrued' WHERE order_id = ?", ids[0]).Error)

	all, total, err := repo.ListDeadLetters(ctx, "", "", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	assert.Equal(t, []string{ids[2], ids[1], ids[0]}, []string{all[0].OrderID, all[1].OrderID, all[2].OrderID})

	vat, total, err := repo.ListDeadLetters(ctx, "", domain.ReasonUnknownVAT, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 2, total)
	assert.Len(t, vat, 2)
	open, total, err := repo.ListDeadLetters(ctx, domain.DeadLetterOpen, domain.ReasonUnknownVAT, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	assert.Equal(t, ids[2], open[0].OrderID)
	page, total, err := repo.ListDeadLetters(ctx, "", "", 1, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total, "the total ignores the page")
	assert.Equal(t, ids[1], page[0].OrderID)

	require.NoError(t, db.Exec("DROP TABLE dead_lettered_completions").Error)
	_, _, err = repo.ListDeadLetters(ctx, "", "", 0, 10)
	assert.Error(t, err)
}

func TestListDeadLetters_ReportsAFailedPageRead(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-find", func(tx *gorm.DB) {
		if _, isRows := tx.Statement.Dest.(*[]repository.DeadLetterModel); isRows {
			_ = tx.AddError(errors.New("find failed"))
		}
	}))
	_, _, err := repo.ListDeadLetters(context.Background(), "", "", 0, 10)
	assert.ErrorContains(t, err, "find failed")
}

func TestLockDeadLetter_UnknownHeldAndSettled(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	d := aDeadLetter(domain.ReasonUnknownVAT)
	save(t, db, repo, d)

	err := run(t, db, func(ctx context.Context) error { _, e := repo.LockDeadLetter(ctx, uuid.NewString()); return e })
	assert.ErrorIs(t, err, domain.ErrNotFound)

	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- run(t, db, func(ctx context.Context) error {
			if _, err := repo.LockDeadLetter(ctx, d.OrderID); err != nil {
				return err
			}
			close(held)
			<-release
			return repo.SettleDeadLetter(ctx, d.OrderID, domain.DeadLetterAccrued, domain.ReasonOther, "settled", t0.Add(time.Hour))
		})
	}()
	<-held
	err = run(t, db, func(ctx context.Context) error { _, e := repo.LockDeadLetter(ctx, d.OrderID); return e })
	assert.ErrorIs(t, err, domain.ErrReplayInProgress)
	close(release)
	require.NoError(t, <-done)

	var got domain.DeadLetter
	require.NoError(t, run(t, db, func(ctx context.Context) (e error) { got, e = repo.LockDeadLetter(ctx, d.OrderID); return }))
	assert.Equal(t, domain.DeadLetterAccrued, got.State)
	assert.Equal(t, domain.ReasonOther, got.Reason)
	assert.Equal(t, "settled", got.Detail)
	assert.Equal(t, 1, got.Replays)
	require.NotNil(t, got.ReplayedAt)
	assert.Equal(t, t0.Add(time.Hour), *got.ReplayedAt)
}

func TestLockDeadLetter_ReportsDatabaseErrors(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-count", func(tx *gorm.DB) {
		if _, isCount := tx.Statement.Dest.(*int64); isCount {
			_ = tx.AddError(errors.New("count failed"))
		}
	}))
	err := run(t, db, func(ctx context.Context) error { _, e := repo.LockDeadLetter(ctx, uuid.NewString()); return e })
	assert.ErrorContains(t, err, "count failed")

	db2 := newDB(t)
	repo2 := repository.NewRepo(db2)
	require.NoError(t, db2.Exec("DROP TABLE dead_lettered_completions").Error)
	err = run(t, db2, func(ctx context.Context) error { _, e := repo2.LockDeadLetter(ctx, uuid.NewString()); return e })
	assert.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestHasAccrual(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	order := uuid.NewString()
	has, err := repo.HasAccrual(ctx, order)
	require.NoError(t, err)
	assert.False(t, has)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.Accrue(ctx, domain.Accrual{ID: uuid.NewString(), CustomerID: "c1", OrderID: order, Points: 5, Basis: "5", CreatedAt: t0}, uuid.NewString())
		return err
	}))
	has, err = repo.HasAccrual(ctx, order)
	require.NoError(t, err)
	assert.True(t, has)
	require.NoError(t, db.Exec("DROP TABLE loyalty_accruals CASCADE").Error)
	_, err = repo.HasAccrual(ctx, order)
	assert.Error(t, err)
}

// slowCustomers answers every customer as the given party type after a pause, so concurrent replays
// overlap if nothing keeps them apart, and counts the lookups.
type slowCustomers struct {
	partyType string
	lookups   atomic.Int32
	perCall   sync.Map // call id (callKey in the context) -> *atomic.Int32
}

type callKeyType struct{}

var callKey callKeyType

func (c *slowCustomers) PartyType(ctx context.Context, _ string) (string, error) {
	c.lookups.Add(1)
	if id, ok := ctx.Value(callKey).(int); ok {
		n, _ := c.perCall.LoadOrStore(id, new(atomic.Int32))
		n.(*atomic.Int32).Add(1)
	}
	time.Sleep(150 * time.Millisecond)
	return c.partyType, nil
}

// Many operators replay the same order at once: the row lock lets exactly one credit it; the
// others are told it is in progress or, arriving after the commit, find it accrued (a no-op).
func TestReplay_ConcurrentReplaysCreditOnce(t *testing.T) {
	const workers = 10
	db := newDB(t)
	repo := repository.NewRepo(db)
	d := aDeadLetter(domain.ReasonUnclassifiedCustomer)
	save(t, db, repo, d)
	cs := &slowCustomers{partyType: "Individual"}
	svc := usecase.New(repo, repository.NewTransactionManager(db), &countingChannel{sends: map[string]int{}}, cs)

	var credited, noop, inProgress atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := svc.ReplayCompleted(context.WithValue(context.Background(), callKey, i), d.OrderID)
			switch {
			case err == nil && res.Credited:
				credited.Add(1)
			case err == nil:
				noop.Add(1)
			case errors.Is(err, domain.ErrReplayInProgress):
				inProgress.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.EqualValues(t, 1, credited.Load(), "credited exactly once")
	assert.EqualValues(t, workers, credited.Load()+noop.Load()+inProgress.Load())
	// The lookup runs before the lock (so the row lock never waits on Customer Management): every
	// replay that read the open row before the winner committed has looked the customer up.
	assert.GreaterOrEqual(t, cs.lookups.Load(), int32(1), "the winner looked the customer up")
	// No call looked the customer up twice: the lookup done before the lock is not redone under it
	// (the customer did not change), so each replay costs Customer Management at most one call.
	var total int32
	cs.perCall.Range(func(id, n any) bool {
		assert.LessOrEqual(t, n.(*atomic.Int32).Load(), int32(1), "call %v looked up more than once", id)
		total += n.(*atomic.Int32).Load()
		return true
	})
	assert.Equal(t, cs.lookups.Load(), total, "every lookup is attributed to a call")
	accounts, err := repo.ListAccounts(context.Background(), "c1")
	require.NoError(t, err)
	require.Len(t, accounts, 1)
	assert.EqualValues(t, 120, accounts[0].Balance, "gross of 100 at 20% VAT, once")
	var accruals int64
	require.NoError(t, db.Raw("SELECT count(*) FROM loyalty_accruals WHERE order_id = ?", d.OrderID).Scan(&accruals).Error)
	assert.EqualValues(t, 1, accruals)
}

// The backstop under the lock: if the dead letter row were not what serialises replays, the
// accrual's unique key per order still credits once.
func TestReplay_TheAccrualKeyIsTheBackstop(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	d := aDeadLetter(domain.ReasonUnclassifiedCustomer)
	save(t, db, repo, d)
	tm := repository.NewTransactionManager(db)
	for range 2 {
		require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
			_, err := repo.Accrue(ctx, domain.Accrual{ID: uuid.NewString(), CustomerID: "c1", OrderID: d.OrderID, Points: 120, Basis: "120.00", CreatedAt: t0}, uuid.NewString())
			return err
		}))
	}
	svc := usecase.New(repo, tm, &countingChannel{sends: map[string]int{}}, &slowCustomers{partyType: "Individual"})
	res, err := svc.ReplayCompleted(context.Background(), d.OrderID)
	require.NoError(t, err)
	assert.False(t, res.Credited)
	assert.Equal(t, domain.DeadLetterAccrued, res.DeadLetter.State)
	accounts, err := repo.ListAccounts(context.Background(), "c1")
	require.NoError(t, err)
	assert.EqualValues(t, 120, accounts[0].Balance)
}

// The replay is audited as the operator; the refusal and the credit are both in the audit trail.
func TestReplay_IsAuditedAsTheOperator(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	d := aDeadLetter(domain.ReasonUnclassifiedCustomer)
	save(t, db, repo, d)
	cs := &slowCustomers{partyType: "Individual"}
	svc := usecase.New(repo, repository.NewTransactionManager(db), &countingChannel{sends: map[string]int{}}, cs)

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "op-9")
	_, err := svc.ReplayCompleted(ctx, d.OrderID)
	require.NoError(t, err)

	var users []string
	require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions
		WHERE action = 'U' AND table_name = 'dead_lettered_completions'`).Scan(&users).Error)
	assert.Equal(t, []string{"op-9"}, users)
	require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions
		WHERE action = 'I' AND table_name = 'loyalty_accruals'`).Scan(&users).Error)
	assert.Equal(t, []string{"op-9"}, users)
}

// The replay reads the dead letter without its lock, so a held row is still readable.
func TestGetDeadLetter_ReadsWithoutTheLock(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	d := aDeadLetter(domain.ReasonUnknownVAT)
	save(t, db, repo, d)

	_, err := repo.GetDeadLetter(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- run(t, db, func(ctx context.Context) error {
			if _, err := repo.LockDeadLetter(ctx, d.OrderID); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	got, err := repo.GetDeadLetter(ctx, d.OrderID)
	require.NoError(t, err)
	assert.Equal(t, d.OrderID, got.OrderID)
	assert.Equal(t, "c1", got.CustomerID)
	assert.Equal(t, domain.DeadLetterOpen, got.State)
	close(release)
	require.NoError(t, <-done)

	require.NoError(t, db.Exec("DROP TABLE dead_lettered_completions").Error)
	_, err = repo.GetDeadLetter(ctx, d.OrderID)
	assert.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}
