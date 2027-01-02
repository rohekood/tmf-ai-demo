package repository_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/usecase"
)

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func TestMigrate_AppliesAndIsIdempotent(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Migrate(url), "a second run has nothing to apply")

	assert.ErrorContains(t, repository.Migrate("postgres://nobody@127.0.0.1:1/none?sslmode=disable"), "failed to initialize migrations")
	restore := repository.SetNewSource(func() (source.Driver, error) { return nil, errors.New("no files") })
	defer restore()
	assert.ErrorContains(t, repository.Migrate(url), "failed to read the embedded migrations")
}

func TestMigrate_ReportsAConflictingSchema(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, openDB(t, url).Exec("CREATE TABLE communication_messages (id int)").Error)
	assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
}

func TestMigrations_DownAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, openDB(t, url).Exec(`INSERT INTO communication_messages
		(id, type, channel_type, state, subject, content, customer_id, order_id, created_at, claimed_at)
		VALUES (?, 'orderCreated', 'email', 'inProgress', 's', 'c', 'c1', ?, now(), now())`, uuid.NewString(), uuid.NewString()).Error)
	require.NoError(t, repository.Steps(url, -1), "the (text)-signature lookup migration is reverted on its own")
	require.NoError(t, repository.Steps(url, -1))
	var claimCol int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'communication_messages' AND column_name = 'claimed_at'`).Scan(&claimCol).Error)
	assert.Zero(t, claimCol, "the claim migration is reverted on its own")
	var state string
	require.NoError(t, openDB(t, url).Raw(`SELECT state FROM communication_messages`).Scan(&state).Error)
	assert.Equal(t, domain.StateInitial, state, "the previous image does not know inProgress: the down moves a claim back to initial")
	require.NoError(t, repository.Steps(url, -1))
	var pinned int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM pg_proc WHERE proname = 'canonicalise_customer_id' AND proconfig::text LIKE '%public%'`).Scan(&pinned).Error)
	assert.Zero(t, pinned, "the search_path pin migration is reverted on its own: the function is back to 000008's")
	require.NoError(t, repository.Steps(url, -1))
	var triggers int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM pg_trigger WHERE tgname = 'a_canonical_customer_id'`).Scan(&triggers).Error)
	assert.Zero(t, triggers, "the canonical customer id migration is reverted on its own")
	require.NoError(t, repository.Steps(url, -1))
	var deadLetters int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'dead_lettered_completions'`).Scan(&deadLetters).Error)
	assert.Zero(t, deadLetters, "the dead-lettered completions migration is reverted on its own")
	require.NoError(t, repository.Steps(url, -1))
	var billCol int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'communication_messages' AND column_name = 'bill_id'`).Scan(&billCol).Error)
	assert.Zero(t, billCol, "the bill messages migration is reverted on its own")
	require.NoError(t, repository.Steps(url, -1))
	var typeCol int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'loyalty_accruals' AND column_name = 'customer_type'`).Scan(&typeCol).Error)
	assert.Zero(t, typeCol, "the customer type migration is reverted on its own")
	require.NoError(t, repository.Steps(url, -1))
	var ledger int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'loyalty_transactions'`).Scan(&ledger).Error)
	assert.Zero(t, ledger, "the ledger migration is reverted on its own")
	require.NoError(t, repository.Steps(url, -1))
	var cols int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'communication_messages' AND column_name = 'attempts'`).Scan(&cols).Error)
	assert.Zero(t, cols, "the attempts migration is reverted on its own")
	require.NoError(t, repository.Steps(url, -2))
	var n int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.tables
		WHERE table_name IN ('communication_messages', 'loyalty_accounts', 'loyalty_accruals')`).Scan(&n).Error)
	assert.Zero(t, n)
	require.NoError(t, repository.Migrate(url))
}

func TestEveryTableHasTheAuditTrigger(t *testing.T) {
	db := newDB(t)
	var tables []string
	require.NoError(t, db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name <> 'schema_migrations'`).Scan(&tables).Error)
	require.ElementsMatch(t, []string{"communication_messages", "loyalty_accounts", "loyalty_accruals", "loyalty_transactions", "dead_lettered_completions"}, tables)
	for _, table := range tables {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.triggers
			WHERE event_object_table = ? AND trigger_name = 'audit_trigger'`, table).Scan(&n).Error)
		assert.Positive(t, n, table+" must be audited")
	}
}

// claim takes the message's claim at at, as the sender does before the channel is called.
func claim(t *testing.T, db *gorm.DB, repo *repository.Repo, id string, at time.Time) {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.ClaimMessage(ctx, id, at) }))
}

func TestEveryWriteIsAuditedAsTheActingUser(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	orderID := uuid.NewString()
	m := domain.NewMessage(domain.TypeOrderCreated, "c1", orderID, t0)

	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, tm.Run(alice, func(ctx context.Context) error {
		_, _, err := repo.CreateMessage(ctx, m)
		return err
	}))
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.ClaimMessage(ctx, m.ID, t0)
	}))
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.MarkMessageSent(ctx, m.ID, t0, t0)
	}))

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'communication_messages' ORDER BY action_tstamp_clk`).Scan(&users).Error)
	assert.Equal(t, []string{"alice", repository.SystemUser, repository.SystemUser}, users, "no user in the context: the service's system user, never the database login")
	assert.Equal(t, "system.customer-engagement", repository.SystemUser)
}

func TestMessages_AreCreatedOncePerOrderAndTypeAndMarkedSent(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	orderID := uuid.NewString()
	first := domain.NewMessage(domain.TypeOrderCreated, "c1", orderID, t0)

	var stored domain.Message
	var inserted bool
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) { stored, inserted, err = repo.CreateMessage(ctx, first); return }))
	assert.True(t, inserted)
	assert.Equal(t, first, stored)

	again := domain.NewMessage(domain.TypeOrderCreated, "c1", orderID, t0.Add(time.Hour))
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) { stored, inserted, err = repo.CreateMessage(ctx, again); return }))
	assert.False(t, inserted, "the unique key on (order, type) refuses the second")
	assert.Equal(t, first.ID, stored.ID, "and the stored one is returned")
	assert.Nil(t, stored.SendTime)

	other := domain.NewMessage(domain.TypeOrderCompleted, "c1", orderID, t0.Add(time.Minute))
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) { stored, inserted, err = repo.CreateMessage(ctx, other); return }))
	assert.True(t, inserted, "another type for the same order is another message")

	sent := t0.Add(2 * time.Second)
	claim(t, db, repo, first.ID, t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.MarkMessageSent(ctx, first.ID, sent, t0) }))
	got, err := repo.GetMessage(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	require.NotNil(t, got.SendTime)
	assert.True(t, sent.Equal(*got.SendTime))

	var count int64
	require.NoError(t, db.Model(&repository.MessageModel{}).Where("order_id = ?", orderID).Count(&count).Error)
	assert.EqualValues(t, 2, count)
}

func TestMessages_AreCreatedOncePerBillAndType(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	billID := uuid.NewString()
	e := domain.BillEvent{BillID: billID, CustomerID: "c1", Period: "2026-12", Currency: "EUR", Gross: "12.00", AmountDue: "2.95", BillDate: "2026-12-25T10:00:00Z"}
	first := domain.NewBillMessage(e, t0)

	var stored domain.Message
	var inserted bool
	create := func(m domain.Message) error {
		return run(t, db, func(ctx context.Context) (err error) { stored, inserted, err = repo.CreateMessage(ctx, m); return })
	}
	require.NoError(t, create(first))
	assert.True(t, inserted)
	assert.Equal(t, first, stored, "a bill message round-trips with its bill and no order")

	require.NoError(t, create(domain.NewBillMessage(e, t0.Add(time.Hour))))
	assert.False(t, inserted, "the unique key on (bill, type) refuses the second")
	assert.Equal(t, first.ID, stored.ID, "and the stored one is returned")

	e.BillID = uuid.NewString()
	require.NoError(t, create(domain.NewBillMessage(e, t0)))
	assert.True(t, inserted, "another bill is another message")

	// A bill message and an order message are told apart by their subject, never merged.
	require.NoError(t, create(domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0)))
	assert.True(t, inserted)
	got, err := repo.GetMessage(context.Background(), first.ID)
	require.NoError(t, err)
	assert.Equal(t, billID, got.BillID)
	assert.Empty(t, got.OrderID)
	page, total, err := repo.ListMessages(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	assert.Len(t, page, 3)
}

func TestCreateMessage_ConcurrentDuplicatesOfABillInsertOne(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	e := domain.BillEvent{BillID: uuid.NewString(), CustomerID: "c1", Period: "2026-12", Currency: "EUR", Gross: "12.00", AmountDue: "2.95", BillDate: "2026-12-25T10:00:00Z"}
	var wg sync.WaitGroup
	var inserted atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, run(t, db, func(ctx context.Context) error {
				_, ok, err := repo.CreateMessage(ctx, domain.NewBillMessage(e, t0))
				if ok {
					inserted.Add(1)
				}
				return err
			}))
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, inserted.Load(), "eight replicas, one notification")
}

func TestMessageTable_HoldsExactlyOneSubjectAndMigration6DropsBillMessagesOnTheWayDown(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	insert := func(order, bill string) error {
		return db.Exec(`INSERT INTO communication_messages (id, type, channel_type, state, subject, content, customer_id, order_id, bill_id, created_at)
			VALUES (gen_random_uuid(), 'x', 'log', 'initial', 's', 'c', 'c1', NULLIF(?, '')::uuid, NULLIF(?, '')::uuid, now())`, order, bill).Error
	}
	o, b := uuid.NewString(), uuid.NewString()
	assert.ErrorContains(t, insert("", ""), "communication_messages_one_subject", "a message about nothing")
	assert.ErrorContains(t, insert(o, b), "communication_messages_one_subject", "a message about both")
	require.NoError(t, insert(o, ""))
	require.NoError(t, insert("", b))

	require.NoError(t, repository.Steps(url, -6), "the (text)-signature lookup, the claim column, the search_path pin, the canonical ids migration, the dead-lettered completions one, then the bill messages one")
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM communication_messages`).Scan(&n).Error)
	assert.EqualValues(t, 1, n, "only the order message is left: order_id is NOT NULL again")
	require.NoError(t, repository.Migrate(url))
}

func TestClaimMessage_MarksItInProgressAndASettleReleasesIt(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	m := domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, m); return err }))

	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.ClaimMessage(ctx, m.ID, t0) }))
	got, err := repo.GetMessage(ctx, m.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateInProgress, got.State)
	require.NotNil(t, got.ClaimedAt)
	assert.True(t, got.ClaimedAt.Equal(t0))

	// A failed send below the ceiling gives the claim back: initial again, for the next attempt.
	var state string
	require.NoError(t, run(t, db, func(ctx context.Context) (e error) { state, e = repo.RecordSendFailure(ctx, m.ID, t0, 3); return }))
	assert.Equal(t, domain.StateInitial, state)
	got, _ = repo.GetMessage(ctx, m.ID)
	assert.Nil(t, got.ClaimedAt)

	// Settling a send clears the claim, whichever way it is settled.
	for _, tc := range []struct {
		name   string
		settle func(context.Context) error
	}{
		{"sent", func(ctx context.Context) error { return repo.MarkMessageSent(ctx, m.ID, t0, t0) }},
		{"resend", func(ctx context.Context) error { return repo.CompleteResend(ctx, m.ID, t0, t0) }},
		{"refusal", func(ctx context.Context) error { return repo.FailResend(ctx, m.ID, t0) }},
		{"ceiling", func(ctx context.Context) error { _, e := repo.RecordSendFailure(ctx, m.ID, t0, 1); return e }},
	} {
		require.NoError(t, db.Exec("UPDATE communication_messages SET state = 'initial' WHERE id = ?", m.ID).Error)
		require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.ClaimMessage(ctx, m.ID, t0) }), tc.name)
		require.NoError(t, run(t, db, tc.settle), tc.name)
		got, _ = repo.GetMessage(ctx, m.ID)
		assert.Nil(t, got.ClaimedAt, tc.name)
		assert.NotEqual(t, domain.StateInProgress, got.State, tc.name)
	}

	// A completed message is not claimed again.
	claim(t, db, repo, m.ID, t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.MarkMessageSent(ctx, m.ID, t0, t0) }))
	err = run(t, db, func(ctx context.Context) error { return repo.ClaimMessage(ctx, m.ID, t0) })
	assert.ErrorIs(t, err, domain.ErrNotFound)
	err = run(t, db, func(ctx context.Context) error { return repo.ClaimMessage(ctx, uuid.NewString(), t0) })
	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.ErrorIs(t, repo.ClaimMessage(ctx, m.ID, t0), repository.ErrNoTransaction)
}

func TestClaimMessage_ReportsADatabaseError(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	require.NoError(t, db.Exec("DROP TABLE communication_messages").Error)
	err := run(t, db, func(ctx context.Context) error { return repo.ClaimMessage(ctx, uuid.NewString(), t0) })
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestRecordSendFailure_CountsAndFailsAtTheCeiling(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	m := domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, m); return err }))

	failure := func() (state string, err error) {
		claim(t, db, repo, m.ID, t0)
		err = run(t, db, func(ctx context.Context) (e error) { state, e = repo.RecordSendFailure(ctx, m.ID, t0, 3); return })
		return
	}
	for i := 1; i <= 2; i++ {
		state, err := failure()
		require.NoError(t, err)
		assert.Equal(t, domain.StateInitial, state, "attempt %d is below the ceiling", i)
		got, err := repo.GetMessage(ctx, m.ID)
		require.NoError(t, err)
		assert.Equal(t, i, got.Attempts)
	}
	state, err := failure()
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, state, "the third failure reaches the ceiling")
	got, err := repo.GetMessage(ctx, m.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, 3, got.Attempts)

	_, err = repo.RecordSendFailure(ctx, m.ID, t0, 3)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	err = run(t, db, func(ctx context.Context) error { _, e := repo.RecordSendFailure(ctx, m.ID, t0, 3); return e })
	assert.ErrorIs(t, err, domain.ErrClaimLost, "a failed message holds no claim: it stays failed")
}

// Many settles of the same claim at once, each in its own transaction: the single UPDATE
// serialises on the row, so the claim settles the message once and every later one finds the claim
// released (domain.ErrClaimLost).
func TestRecordSendFailure_ConcurrentSettlesOfOneClaimCountOnce(t *testing.T) {
	const workers = 12
	db := newDB(t)
	repo := repository.NewRepo(db)
	m := domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, m); return err }))
	claim(t, db, repo, m.ID, t0)

	var counted, lost atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := run(t, db, func(ctx context.Context) error {
				_, err := repo.RecordSendFailure(ctx, m.ID, t0, 3)
				return err
			})
			switch {
			case err == nil:
				counted.Add(1)
			case errors.Is(err, domain.ErrClaimLost):
				lost.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	got, err := repo.GetMessage(context.Background(), m.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Attempts, "one claim, one counted failure")
	assert.EqualValues(t, 1, counted.Load())
	assert.EqualValues(t, workers-1, lost.Load(), "the rest find the claim released")
}

// The takeover race: a sender frozen past StaleClaim settles late, after an operator's resend took
// the claim over. Whatever the late settle is, it changes nothing and reports ErrClaimLost; the
// takeover's claim settles the message.
func TestSettles_AreFencedByTheClaim(t *testing.T) {
	first, takeover := t0, t0.Add(time.Hour)
	settles := map[string]func(ctx context.Context, repo *repository.Repo, id string) error{
		"sent": func(ctx context.Context, r *repository.Repo, id string) error {
			return r.MarkMessageSent(ctx, id, takeover, first)
		},
		"failure": func(ctx context.Context, r *repository.Repo, id string) error {
			_, e := r.RecordSendFailure(ctx, id, first, 1)
			return e
		},
		"resend": func(ctx context.Context, r *repository.Repo, id string) error {
			return r.CompleteResend(ctx, id, takeover, first)
		},
		"refusal": func(ctx context.Context, r *repository.Repo, id string) error { return r.FailResend(ctx, id, first) },
	}
	for name, late := range settles {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db)
			m := seedMessage(t, db, repo, domain.StateInitial, 0)
			claim(t, db, repo, m.ID, first)
			claim(t, db, repo, m.ID, takeover) // the operator's takeover replaces the claim

			err := run(t, db, func(ctx context.Context) error { return late(ctx, repo, m.ID) })
			assert.ErrorIs(t, err, domain.ErrClaimLost)
			got, err := repo.GetMessage(context.Background(), m.ID)
			require.NoError(t, err)
			assert.Equal(t, domain.StateInProgress, got.State, "the takeover's claim is untouched")
			require.NotNil(t, got.ClaimedAt)
			assert.True(t, got.ClaimedAt.Equal(takeover))
			assert.Zero(t, got.Attempts)
			assert.Nil(t, got.SendTime)

			// The takeover settles with its own claim.
			require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.MarkMessageSent(ctx, m.ID, takeover, takeover) }))
			got, _ = repo.GetMessage(context.Background(), m.ID)
			assert.Equal(t, domain.StateCompleted, got.State)

			// A settle of a message whose claim was released (a late one after the takeover settled).
			err = run(t, db, func(ctx context.Context) error { return late(ctx, repo, m.ID) })
			assert.ErrorIs(t, err, domain.ErrClaimLost)
			got, _ = repo.GetMessage(context.Background(), m.ID)
			assert.Equal(t, domain.StateCompleted, got.State, "a completed message is not reopened by a late settle")
		})
	}
}

// The claim is stored at microsecond precision: the time a sender claims at, truncated to it,
// matches the row exactly, so the fence never refuses its own claim.
func TestSettle_MatchesAMicrosecondClaim(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	m := seedMessage(t, db, repo, domain.StateInitial, 0)
	at := t0.Add(123456 * time.Microsecond)
	claim(t, db, repo, m.ID, at)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.MarkMessageSent(ctx, m.ID, at, at) }))
}

func TestOrderCustomer_IsTheCustomerOfTheOrdersFirstMessage(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	orderID := uuid.NewString()

	got, err := repo.OrderCustomer(ctx, orderID)
	require.NoError(t, err)
	assert.Empty(t, got, "no message, no customer")

	for i, typ := range []string{domain.TypeOrderCreated, domain.TypeOrderCompleted} {
		m := domain.NewMessage(typ, "c"+string(rune('1'+i)), orderID, t0.Add(time.Duration(i)*time.Minute))
		require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, m); return err }))
	}
	got, err = repo.OrderCustomer(ctx, orderID)
	require.NoError(t, err)
	assert.Equal(t, "c1", got)
}

func TestCreateMessage_ConcurrentDuplicatesInsertOne(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	orderID := uuid.NewString()
	var wg sync.WaitGroup
	var inserted atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := domain.NewMessage(domain.TypeOrderCompleted, "c1", orderID, t0)
			assert.NoError(t, run(t, db, func(ctx context.Context) error {
				_, ok, err := repo.CreateMessage(ctx, m)
				if ok {
					inserted.Add(1)
				}
				return err
			}))
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, inserted.Load())
}

func TestListAndGetMessages(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 3; i++ {
		m := domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0.Add(time.Duration(i)*time.Minute))
		ids = append(ids, m.ID)
		require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, m); return err }))
	}
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, "c2", uuid.NewString(), t0))
		return err
	}))

	page, total, err := repo.ListMessages(ctx, "c1", 0, 2)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, page, 2)
	assert.Equal(t, []string{ids[2], ids[1]}, []string{page[0].ID, page[1].ID}, "newest first")
	page, _, err = repo.ListMessages(ctx, "c1", 2, 2)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, ids[0], page[0].ID)
	none, total, err := repo.ListMessages(ctx, "nobody", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, none)
	assert.Zero(t, total)

	_, err = repo.GetMessage(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func accrual(customer, orderID string, points int64) domain.Accrual {
	return domain.Accrual{ID: uuid.NewString(), CustomerID: customer, OrderID: orderID, Points: points, Basis: "10.50", Currency: "EUR", CreatedAt: t0}
}

func TestAccrue_RecordsTheCustomerTypeThatDecidedTheBasis(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	for orderType, want := range map[string]string{domain.CustomerB2C: "B2C", domain.CustomerB2B: "B2B"} {
		a := accrual("c-"+orderType, uuid.NewString(), 3)
		a.CustomerType = orderType
		require.NoError(t, run(t, db, func(ctx context.Context) error { _, err := repo.Accrue(ctx, a, uuid.NewString()); return err }))
		var got string
		require.NoError(t, db.Model(&repository.AccrualModel{}).Where("order_id = ?", a.OrderID).Select("customer_type").Scan(&got).Error)
		assert.Equal(t, want, got)
	}
	bad := accrual("c-bad", uuid.NewString(), 3)
	bad.CustomerType = "B2X"
	err := run(t, db, func(ctx context.Context) error { _, err := repo.Accrue(ctx, bad, uuid.NewString()); return err })
	assert.Error(t, err, "the table only knows B2C and B2B")
}

func TestAccrue_CreditsOncePerOrder(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	order := uuid.NewString()
	accrue := func(a domain.Accrual) (ok bool) {
		require.NoError(t, run(t, db, func(ctx context.Context) (err error) { ok, err = repo.Accrue(ctx, a, uuid.NewString()); return }))
		return ok
	}

	assert.True(t, accrue(accrual("c1", order, 10)))
	assert.False(t, accrue(accrual("c1", order, 10)), "the same order again: nothing recorded")
	assert.False(t, accrue(accrual("c1", order, 500)), "whatever the points of the redelivery")
	assert.True(t, accrue(accrual("c1", uuid.NewString(), 5)), "another order credits the same account")
	assert.True(t, accrue(accrual("c2", uuid.NewString(), 7)))

	accounts, err := repo.ListAccounts(ctx, "c1")
	require.NoError(t, err)
	require.Len(t, accounts, 1)
	assert.EqualValues(t, 15, accounts[0].Balance)
	assert.Equal(t, "c1", accounts[0].CustomerID)

	got, err := repo.GetAccount(ctx, accounts[0].ID)
	require.NoError(t, err)
	assert.Equal(t, accounts[0], got)

	var accruals int64
	require.NoError(t, db.Model(&repository.AccrualModel{}).Where("customer_id = ?", "c1").Count(&accruals).Error)
	assert.EqualValues(t, 2, accruals)
	var basis string
	require.NoError(t, db.Model(&repository.AccrualModel{}).Where("order_id = ?", order).Select("basis").Scan(&basis).Error)
	assert.Equal(t, "10.50", basis)
	var rows []repository.AccrualModel
	require.NoError(t, db.Where("customer_id = ?", "c1").Find(&rows).Error)
	require.Len(t, rows, 2)
	for _, row := range rows {
		assert.Nil(t, row.CustomerType, "an accrual without a customer type is stored without one")
	}

	none, err := repo.ListAccounts(ctx, "nobody")
	require.NoError(t, err)
	assert.Empty(t, none)
	_, err = repo.GetAccount(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestAccrue_ConcurrentRedeliveriesCreditOnce(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	order := uuid.NewString()
	var wg sync.WaitGroup
	var credited atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := accrual("c1", order, 10)
			assert.NoError(t, run(t, db, func(ctx context.Context) error {
				ok, err := repo.Accrue(ctx, a, uuid.NewString())
				if ok {
					credited.Add(1)
				}
				return err
			}))
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, credited.Load())
	accounts, err := repo.ListAccounts(context.Background(), "c1")
	require.NoError(t, err)
	require.Len(t, accounts, 1)
	assert.EqualValues(t, 10, accounts[0].Balance)
}

func TestAccrue_RollsBackTheLedgerWhenTheAccountFails(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	order := uuid.NewString()
	// A negative balance violates the account's CHECK: the accrual row must go with it.
	err := run(t, db, func(ctx context.Context) error {
		_, err := repo.Accrue(ctx, accrual("c1", order, -5), uuid.NewString())
		return err
	})
	require.Error(t, err)
	var n int64
	require.NoError(t, db.Model(&repository.AccrualModel{}).Count(&n).Error)
	assert.Zero(t, n)
}

func TestWritesRefuseAContextWithoutATransaction(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	ctx := context.Background()
	_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, "c", uuid.NewString(), t0))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.MarkMessageSent(ctx, uuid.NewString(), t0, t0), repository.ErrNoTransaction)
	_, err = repo.Accrue(ctx, accrual("c", uuid.NewString(), 1), uuid.NewString())
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

// failOn makes every statement of the kind on the table fail with the returned error.
func failOn(db *gorm.DB, kind, table string) error {
	boom := errors.New("injected " + kind + " failure on " + table)
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(boom)
		}
	}
	name := "fail:" + kind + ":" + table
	switch kind {
	case "query":
		_ = db.Callback().Query().Before("gorm:query").Register(name, fail)
	case "create":
		_ = db.Callback().Create().Before("gorm:create").Register(name, fail)
	case "update":
		_ = db.Callback().Update().Before("gorm:update").Register(name, fail)
	}
	return boom
}

func TestDatabaseFailuresAreReturned(t *testing.T) {
	ctx := context.Background()
	orderID := uuid.NewString()
	msg := domain.NewMessage(domain.TypeOrderCreated, "c1", orderID, t0)

	t.Run("insert message", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "create", "communication_messages")
		err := run(t, db, func(ctx context.Context) error {
			_, _, err := repository.NewRepo(db).CreateMessage(ctx, msg)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("read the existing message", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, msg); return err }))
		boom := failOn(db, "query", "communication_messages")
		err := run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, msg); return err })
		assert.ErrorIs(t, err, boom)
	})
	t.Run("mark sent", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "update", "communication_messages")
		err := run(t, db, func(ctx context.Context) error { return repository.NewRepo(db).MarkMessageSent(ctx, msg.ID, t0, t0) })
		assert.ErrorIs(t, err, boom)
	})
	t.Run("record a send failure", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "update", "communication_messages")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).RecordSendFailure(ctx, msg.ID, t0, 3)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("look up the order's customer", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "communication_messages")
		_, err := repository.NewRepo(db).OrderCustomer(ctx, orderID)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("list and get messages", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "communication_messages")
		repo := repository.NewRepo(db)
		_, _, err := repo.ListMessages(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
		_, err = repo.GetMessage(ctx, msg.ID)
		assert.ErrorIs(t, err, boom, "a failure that is not a missing row is not a 404")
	})
	t.Run("insert the page query after the count", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		calls := 0
		boom := errors.New("page failed")
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-second", func(tx *gorm.DB) {
			calls++
			if calls == 2 {
				_ = tx.AddError(boom)
			}
		}))
		_, _, err := repo.ListMessages(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("insert accrual", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "create", "loyalty_accruals")
		err := run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).Accrue(ctx, accrual("c1", orderID, 1), uuid.NewString())
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("accounts", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "loyalty_accounts")
		repo := repository.NewRepo(db)
		_, err := repo.ListAccounts(ctx, "c1")
		assert.ErrorIs(t, err, boom)
		_, err = repo.GetAccount(ctx, uuid.NewString())
		assert.ErrorIs(t, err, boom)
	})
}

// seedMessage stores a message in the state with the attempts and returns it.
func seedMessage(t *testing.T, db *gorm.DB, repo *repository.Repo, state string, attempts int) domain.Message {
	t.Helper()
	m := domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateMessage(ctx, m); return err }))
	require.NoError(t, db.Exec("UPDATE communication_messages SET state = ?, attempts = ? WHERE id = ?", state, attempts, m.ID).Error)
	return m
}

func TestResendRepository_LocksCompletesAndFails(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()

	m := seedMessage(t, db, repo, domain.StateFailed, 3)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		got, err := repo.LockMessageForResend(ctx, m.ID)
		assert.Equal(t, m.ID, got.ID)
		assert.Equal(t, domain.StateFailed, got.State)
		return err
	}))
	claim(t, db, repo, m.ID, t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CompleteResend(ctx, m.ID, t0, t0) }))
	got, err := repo.GetMessage(ctx, m.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Zero(t, got.Attempts)
	assert.Equal(t, t0, got.SendTime.UTC())

	require.NoError(t, db.Exec("UPDATE communication_messages SET state = 'failed' WHERE id = ?", m.ID).Error)
	claim(t, db, repo, m.ID, t0)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.FailResend(ctx, m.ID, t0) }))
	got, err = repo.GetMessage(ctx, m.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, 1, got.Attempts)

	err = run(t, db, func(ctx context.Context) error { _, e := repo.LockMessageForResend(ctx, uuid.NewString()); return e })
	assert.ErrorIs(t, err, domain.ErrNotFound)

	_, err = repo.LockMessageForResend(ctx, m.ID)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.CompleteResend(ctx, m.ID, t0, t0), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.FailResend(ctx, m.ID, t0), repository.ErrNoTransaction)
}

func TestLockMessageForResend_ARowAnotherTransactionHoldsIsInProgress(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	m := seedMessage(t, db, repo, domain.StateFailed, 3)

	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- run(t, db, func(ctx context.Context) error {
			if _, err := repo.LockMessageForResend(ctx, m.ID); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	err := run(t, db, func(ctx context.Context) error { _, e := repo.LockMessageForResend(ctx, m.ID); return e })
	assert.ErrorIs(t, err, domain.ErrResendInProgress)
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, e := repo.LockMessageForResend(ctx, m.ID); return e }), "free again")
}

func TestLockMessageForResend_ReportsADatabaseError(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	require.NoError(t, db.Exec("DROP TABLE communication_messages CASCADE").Error)
	err := run(t, db, func(ctx context.Context) error { _, e := repo.LockMessageForResend(ctx, uuid.NewString()); return e })
	assert.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestLockMessageForResend_ReportsAFailedExistenceCheck(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	// The lock finds no row, then the read that tells an unknown id from a held one fails.
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-count", func(tx *gorm.DB) {
		if _, isCount := tx.Statement.Dest.(*int64); isCount {
			_ = tx.AddError(errors.New("count failed"))
		}
	}))
	err := run(t, db, func(ctx context.Context) error { _, e := repo.LockMessageForResend(ctx, uuid.NewString()); return e })
	assert.ErrorContains(t, err, "count failed")
}

// countingChannel counts the sends of each message and holds each for a moment, so concurrent
// resends overlap if nothing keeps them apart.
type countingChannel struct {
	mu    sync.Mutex
	sends map[string]int
	err   error
}

func (c *countingChannel) Send(_ context.Context, m domain.Message) error {
	time.Sleep(100 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sends[m.ID]++
	return c.err
}

type noCustomers struct{}

func (noCustomers) PartyType(context.Context, string) (string, error) { return "", domain.ErrNotFound }

// Many operators resend the same message at once: the row lock lets exactly one send it; the
// others are told it is in progress, or, arriving after it committed, find it completed.
func TestResend_ConcurrentResendsSendOnce(t *testing.T) {
	for _, state := range []string{domain.StateFailed, domain.StateInitial} {
		const workers = 10
		db := newDB(t)
		repo := repository.NewRepo(db)
		m := seedMessage(t, db, repo, state, 3)
		ch := &countingChannel{sends: map[string]int{}}
		svc := usecase.New(repo, repository.NewTransactionManager(db), ch, noCustomers{})

		var ok, inProgress atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				got, err := svc.Resend(context.Background(), m.ID)
				switch {
				case err == nil:
					assert.Equal(t, domain.StateCompleted, got.State)
					ok.Add(1)
				case errors.Is(err, domain.ErrResendInProgress):
					inProgress.Add(1)
				default:
					t.Errorf("unexpected error: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()

		assert.Equal(t, 1, ch.sends[m.ID], "%s: sent exactly once", state)
		assert.GreaterOrEqual(t, ok.Load(), int32(1))
		assert.EqualValues(t, workers, ok.Load()+inProgress.Load())
		got, err := repo.GetMessage(context.Background(), m.ID)
		require.NoError(t, err)
		assert.Equal(t, domain.StateCompleted, got.State)
		assert.Zero(t, got.Attempts)

		again, err := svc.Resend(context.Background(), m.ID)
		require.NoError(t, err, "a later resend of the completed message is a no-op")
		assert.Equal(t, domain.StateCompleted, again.State)
		assert.Equal(t, 1, ch.sends[m.ID])
	}
}

// A resend of an initial message while the event consumer delivers it (and consumers racing each
// other): the claim lets exactly one send it; a loser is told to retry, and the retry finds it
// completed.
func TestDeliver_ConcurrentDeliveriesAndResendsSendOnce(t *testing.T) {
	const workers = 8
	db := newDB(t)
	repo := repository.NewRepo(db)
	ch := &countingChannel{sends: map[string]int{}}
	svc := usecase.New(repo, repository.NewTransactionManager(db), ch, noCustomers{})
	e := domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "c1"}

	// The message exists and is initial, as after a first delivery whose commit was lost.
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, e.CustomerID, e.OrderID, t0))
		return err
	}))
	var id string
	require.NoError(t, db.Raw("SELECT id FROM communication_messages WHERE order_id = ?", e.OrderID).Scan(&id).Error)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var err error
			if i%2 == 0 {
				err = svc.OrderCreated(context.Background(), e)
			} else {
				_, err = svc.Resend(context.Background(), id)
			}
			if err != nil && !errors.Is(err, domain.ErrResendInProgress) {
				t.Errorf("worker %d: %v", i, err)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, 1, ch.sends[id], "sent exactly once")
	got, err := repo.GetMessage(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)

	require.NoError(t, svc.OrderCreated(context.Background(), e), "a redelivery")
	assert.Equal(t, 1, ch.sends[id])
}

func TestDeliver_AFailedSendIsCountedAndCommitted(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ch := &countingChannel{sends: map[string]int{}, err: errors.New("down")}
	svc := usecase.New(repo, repository.NewTransactionManager(db), ch, noCustomers{})
	e := domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "c1"}

	require.Error(t, svc.OrderCreated(context.Background(), e))

	var attempts int
	var state string
	require.NoError(t, db.Raw("SELECT attempts, state FROM communication_messages WHERE order_id = ?", e.OrderID).Row().Scan(&attempts, &state))
	assert.Equal(t, 1, attempts, "the count survives the returned error")
	assert.Equal(t, domain.StateInitial, state)
}

func TestResend_ARefusedResendIsRecordedAndCanBeRepeated(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	m := seedMessage(t, db, repo, domain.StateFailed, 3)
	ch := &countingChannel{sends: map[string]int{}, err: errors.New("down")}
	svc := usecase.New(repo, repository.NewTransactionManager(db), ch, noCustomers{})

	_, err := svc.Resend(context.Background(), m.ID)
	assert.ErrorIs(t, err, domain.ErrSendFailed)
	got, err := repo.GetMessage(context.Background(), m.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, 1, got.Attempts, "reset, then the one refusal")

	ch.err = nil
	_, err = svc.Resend(context.Background(), m.ID)
	require.NoError(t, err)
	got, err = repo.GetMessage(context.Background(), m.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Equal(t, 2, ch.sends[m.ID])
}
