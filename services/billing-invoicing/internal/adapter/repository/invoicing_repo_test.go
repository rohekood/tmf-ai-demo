package repository_test

import (
	"context"
	"errors"
	"strings"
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
	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
)

var t0 = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

// bill is a bill of one recurring line (2 x 49.99 net at 20% VAT) for the charge.
func bill(account, period, currency, chargeID string) domain.Bill {
	return domain.Bill{
		ID: uuid.NewString(), BillingAccountID: account, Period: period,
		PeriodStart: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), PeriodEnd: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Currency: currency, Net: 9998, Tax: 2000, Gross: 11998, Prepaid: 11998, State: domain.StateNew, BillDate: t0,
		Lines: []domain.Line{{
			ChargeID: chargeID, Type: domain.TypeRecurring, Description: "order o1 item i1", OrderID: "o1", ItemID: "i1",
			OfferingID: "off-1", Quantity: 2, Net: 9998, TaxRate: "0.2000", Tax: 2000, Gross: 11998, Prepaid: 11998, RatedAt: t0,
		}},
	}
}

// pending is the bill as it reads back: with its collection, waiting to be charged since the bill was issued.
func pending(b domain.Bill) domain.Bill {
	b.Collection = &domain.Collection{BillID: b.ID, BillingAccountID: b.BillingAccountID, State: domain.CollectionPending, NextAttemptAt: b.BillDate, UpdatedAt: b.BillDate}
	return b
}

func create(t *testing.T, db *gorm.DB, bills ...domain.Bill) error {
	t.Helper()
	return run(t, db, func(ctx context.Context) error { return repository.NewRepo(db).CreateBills(ctx, bills) })
}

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
	require.NoError(t, openDB(t, url).Exec("CREATE TABLE bills (id int)").Error)
	assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
}

func TestMigrations_DownAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, -13))
	var n int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name IN ('bills', 'bill_lines', 'terminated_items', 'credit_notes', 'order_sagas', 'payment_allocations', 'bill_collections', 'bill_dunning', 'bill_cycle_runs')`).Scan(&n).Error)
	assert.Zero(t, n)
	require.NoError(t, repository.Migrate(url))
}

// A bill made before migration 000003 billed its recurring lines in full: the migration marks them
// as paid at checkout and the bill's prepaid amount is the sum of its lines'.
func TestMigration3_MarksEarlierRecurringLinesPrepaid(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 2))
	db := openDB(t, url)
	require.NoError(t, db.Exec(`INSERT INTO bills (id, billing_account_id, period, period_start, period_end, currency, net_minor, tax_minor, gross_minor, bill_date)
		VALUES ('00000000-0000-0000-0000-000000000001', 'c1', '2026-12', now(), now(), 'EUR', 10100, 2010, 12110, now())`).Error)
	require.NoError(t, db.Exec(`INSERT INTO bill_lines (id, bill_id, position, charge_id, type, quantity, net_minor, tax_rate, tax_minor, gross_minor, rated_at) VALUES
		('00000000-0000-0000-0000-0000000000a1', '00000000-0000-0000-0000-000000000001', 0, '00000000-0000-0000-0000-0000000000c1', 'recurring', 1, 10000, 0.2, 2000, 12000, now()),
		('00000000-0000-0000-0000-0000000000a2', '00000000-0000-0000-0000-000000000001', 1, '00000000-0000-0000-0000-0000000000c2', 'oneTime', 1, 100, 0.1, 10, 110, now())`).Error)
	require.NoError(t, repository.Migrate(url))

	var prepaid []int64
	require.NoError(t, db.Raw(`SELECT prepaid_minor FROM bill_lines ORDER BY position`).Scan(&prepaid).Error)
	assert.Equal(t, []int64{12000, 0}, prepaid)
	var bills int64
	require.NoError(t, db.Raw(`SELECT prepaid_minor FROM bills`).Scan(&bills).Error)
	assert.Equal(t, int64(12000), bills)
}

// A checkout allocation made before migration 000009 stored the payment's remaining amount; it now
// stores what it took off the bill (the lines' gross), so the amounts add up to the bill's prepaid,
// and the migration moves the rounding cents over (and back).
func TestMigration9_CheckoutAllocationAmountIsWhatTheBillTook(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 8))
	db := openDB(t, url)
	require.NoError(t, db.Exec(`INSERT INTO bills (id, billing_account_id, period, period_start, period_end, currency, net_minor, tax_minor, gross_minor, prepaid_minor, bill_date)
		VALUES ('00000000-0000-0000-0000-000000000001', 'c1', '2026-12', now(), now(), 'EUR', 9998, 2000, 11998, 11998, now())`).Error)
	require.NoError(t, db.Exec(`INSERT INTO payment_allocations (payment_id, bill_id, billing_account_id, kind, order_id, amount_minor, rounding_minor, allocated_at) VALUES
		('00000000-0000-0000-0000-0000000000a1', '00000000-0000-0000-0000-000000000001', 'c1', 'checkout', 'o1', 11997, 1, now()),
		('00000000-0000-0000-0000-0000000000a2', '00000000-0000-0000-0000-000000000001', 'c1', 'checkout', 'o2', 500, -2, now()),
		('00000000-0000-0000-0000-0000000000a3', '00000000-0000-0000-0000-000000000001', 'c1', 'checkout', 'o3', 700, 0, now())`).Error)
	amounts := func() []int64 {
		var got []int64
		require.NoError(t, db.Raw(`SELECT amount_minor FROM payment_allocations ORDER BY order_id`).Scan(&got).Error)
		return got
	}

	require.NoError(t, repository.Migrate(url))
	assert.Equal(t, []int64{11998, 498, 700}, amounts())
	require.NoError(t, repository.Steps(url, -5))
	assert.Equal(t, []int64{11997, 500, 700}, amounts())
}

// outbox_events is the one table without the trigger, on purpose (migration 000004); its test
// (TestOutboxEvents_TableRefusesAnUnknownStatusAndIsNotAudited) pins that it stays so.
func TestEveryTableHasTheAuditTrigger(t *testing.T) {
	db := newDB(t)
	var tables []string
	require.NoError(t, db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name NOT IN ('schema_migrations', 'outbox_events')`).Scan(&tables).Error)
	require.ElementsMatch(t, []string{"bills", "bill_lines", "terminated_items", "credit_notes", "order_sagas", "payment_allocations", "bill_collections", "bill_dunning", "bill_cycle_runs"}, tables)
	for _, table := range tables {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.triggers
			WHERE event_object_table = ? AND trigger_name = 'audit_trigger'`, table).Scan(&n).Error)
		assert.Positive(t, n, table+" must be audited")
	}
}

func TestEveryWriteIsAuditedAsTheActingUser(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)

	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, tm.Run(alice, func(ctx context.Context) error {
		return repo.CreateBills(ctx, []domain.Bill{bill("c1", "2026-12", "EUR", uuid.NewString())})
	}))
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.CreateBills(ctx, []domain.Bill{bill("c2", "2026-12", "EUR", uuid.NewString())})
	}))

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'bills' ORDER BY action_tstamp_clk`).Scan(&users).Error)
	assert.Equal(t, []string{"alice", repository.SystemUser}, users, "no user in the context: the service's system user, never the database login")
	assert.Equal(t, "system.billing-invoicing", repository.SystemUser)
}

func TestCreateAndReadBills(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	ch1, ch2 := uuid.NewString(), uuid.NewString()
	b := bill("c1", "2026-12", "EUR", ch1)
	b.Lines = append(b.Lines, domain.Line{ChargeID: ch2, Type: domain.TypeOneTime, Description: "fee", Quantity: 1, Net: 100,
		TaxRate: "0.1000", Tax: 10, Gross: 110, RatedAt: t0.Add(time.Hour)})
	b.Net, b.Tax, b.Gross = 10098, 2010, 12108
	usd := bill("c1", "2026-12", "USD", uuid.NewString())
	usd.BillDate = t0.Add(time.Minute)
	nov := bill("c1", "2026-11", "EUR", uuid.NewString())
	nov.BillDate = t0.Add(-time.Hour)
	other := bill("c2", "2026-12", "EUR", uuid.NewString())
	require.NoError(t, create(t, db, b, usd, nov, other))

	got, err := repo.GetBill(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, pending(b), got, "a bill and its lines in order, as stored, with its collection waiting to be charged")

	period, err := repo.BillsOfPeriod(ctx, "c1", "2026-12")
	require.NoError(t, err)
	require.Len(t, period, 2)
	assert.Equal(t, []string{"EUR", "USD"}, []string{period[0].Currency, period[1].Currency})
	none, err := repo.BillsOfPeriod(ctx, "c1", "2026-10")
	require.NoError(t, err)
	assert.Empty(t, none)

	billed, err := repo.BilledCharges(ctx, []string{ch1, ch2, uuid.NewString()})
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{ch1: true, ch2: true}, billed)
	billed, err = repo.BilledCharges(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, billed)

	list, total, err := repo.ListBills(ctx, "c1", 0, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	require.Len(t, list, 2)
	assert.Equal(t, usd.ID, list[0].ID, "newest first")
	assert.Equal(t, b.ID, list[1].ID)
	assert.Len(t, list[1].Lines, 2)
	rest, _, err := repo.ListBills(ctx, "c1", 2, 2)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	assert.Equal(t, nov.ID, rest[0].ID)
	empty, total, err := repo.ListBills(ctx, "nobody", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, empty)
	assert.Zero(t, total)

	_, err = repo.GetBill(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// The database is the last guard of "a bill run never bills twice" and "a charge is on exactly
// one bill": the unique keys refuse what the use case should never send.
func TestUniqueKeysRefuseDoubleBilling(t *testing.T) {
	db := newDB(t)
	ch := uuid.NewString()
	require.NoError(t, create(t, db, bill("c1", "2026-12", "EUR", ch)))

	assert.Error(t, create(t, db, bill("c1", "2026-12", "EUR", uuid.NewString())), "one bill per account, period and currency")
	assert.Error(t, create(t, db, bill("c1", "2027-01", "EUR", ch)), "one line per charge, whatever the period or account")
	assert.Error(t, create(t, db, bill("c2", "2026-12", "EUR", ch)))
	var bills, lines int64
	require.NoError(t, db.Raw("SELECT count(*) FROM bills").Scan(&bills).Error)
	require.NoError(t, db.Raw("SELECT count(*) FROM bill_lines").Scan(&lines).Error)
	assert.Equal(t, int64(1), bills, "a refused run is rolled back whole")
	assert.Equal(t, int64(1), lines)
}

func TestTablesRefuseWrongAmounts(t *testing.T) {
	db := newDB(t)
	wrongGross := bill("c1", "2026-12", "EUR", uuid.NewString())
	wrongGross.Gross++
	assert.Error(t, create(t, db, wrongGross))
	wrongLine := bill("c1", "2026-12", "EUR", uuid.NewString())
	wrongLine.Lines[0].Gross++
	assert.Error(t, create(t, db, wrongLine))
	badRate := bill("c1", "2026-12", "EUR", uuid.NewString())
	badRate.Lines[0].TaxRate = "1.5000"
	assert.Error(t, create(t, db, badRate))
	overPrepaid := bill("c1", "2026-12", "EUR", uuid.NewString())
	overPrepaid.Lines[0].Prepaid = overPrepaid.Lines[0].Gross + 1
	assert.Error(t, create(t, db, overPrepaid), "a line cannot be paid for more than its gross")
	negativePrepaid := bill("c1", "2026-12", "EUR", uuid.NewString())
	negativePrepaid.Prepaid = -1
	assert.Error(t, create(t, db, negativePrepaid))
	negativeCharge := bill("c1", "2026-12", "EUR", uuid.NewString())
	negativeCharge.Lines[0].Net, negativeCharge.Lines[0].Tax, negativeCharge.Lines[0].Gross, negativeCharge.Lines[0].Prepaid = -100, 0, -100, 0
	assert.Error(t, create(t, db, negativeCharge), "only a credit line is negative")
	badPeriod := bill("c1", "december", "EUR", uuid.NewString())
	assert.Error(t, create(t, db, badPeriod))
}

// Two concurrent runs of one account hold the account lock one after the other: the second only
// proceeds once the first committed, so it sees what the first did.
func TestLockAccountSerialisesRunsOfOneAccountOnly(t *testing.T) {
	db := newDB(t)
	tm := repository.NewTransactionManager(db)
	repo := repository.NewRepo(db)
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
				if err := repo.LockAccount(ctx, "c1"); err != nil {
					return err
				}
				n := inside.Add(1)
				for {
					m := maxInside.Load()
					if n <= m || maxInside.CompareAndSwap(m, n) {
						break
					}
				}
				time.Sleep(50 * time.Millisecond)
				inside.Add(-1)
				return nil
			}))
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(1), maxInside.Load(), "never two runs of the same account at once")

	// Another account is not blocked by a held lock.
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		require.NoError(t, repo.LockAccount(ctx, "c1"))
		done := make(chan error, 1)
		go func() {
			done <- tm.Run(context.Background(), func(ctx context.Context) error { return repo.LockAccount(ctx, "c2") })
		}()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("a lock on c2 waited for the lock on c1")
		}
		return nil
	}))
}

func TestWritesRefuseAContextWithoutATransaction(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	assert.ErrorIs(t, repo.CreateBills(context.Background(), []domain.Bill{bill("c1", "2026-12", "EUR", uuid.NewString())}), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.LockAccount(context.Background(), "c1"), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.RecordTerminations(context.Background(), "c1", nil, "t"), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.SaveCredits(context.Background(), "c1", nil, nil, t0), repository.ErrNoTransaction)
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
	insert := func(table string) func(t *testing.T) {
		return func(t *testing.T) {
			db := newDB(t)
			boom := failOn(db, "create", table)
			assert.ErrorIs(t, create(t, db, bill("c1", "2026-12", "EUR", uuid.NewString())), boom)
		}
	}
	t.Run("insert bill", insert("bills"))
	t.Run("insert lines", insert("bill_lines"))
	t.Run("record terminations", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "create", "terminated_items")
		err := run(t, db, func(ctx context.Context) error {
			return repository.NewRepo(db).RecordTerminations(ctx, "c1", []domain.Termination{{OrderID: "o1", ItemKey: "i1", At: t0}}, "term-1")
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("terminations", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "terminated_items")
		_, err := repository.NewRepo(db).Terminations(ctx, "c1")
		assert.ErrorIs(t, err, boom)
	})

	t.Run("credit notes", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		boom := failOn(db, "create", "credit_notes")
		err := run(t, db, func(ctx context.Context) error {
			return repo.SaveCredits(ctx, "c1", []domain.CreditNote{credit("c1", uuid.NewString())}, nil, t0)
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("mark settled", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "update", "terminated_items")
		err := run(t, db, func(ctx context.Context) error {
			return repository.NewRepo(db).SaveCredits(ctx, "c1", nil, []domain.Termination{{OrderID: "o1", ItemKey: "i1"}}, t0)
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("apply a credit", func(t *testing.T) {
		db := newDB(t)
		n := credit("c1", uuid.NewString())
		require.NoError(t, run(t, db, func(ctx context.Context) error {
			return repository.NewRepo(db).SaveCredits(ctx, "c1", []domain.CreditNote{n}, nil, t0)
		}))
		boom := failOn(db, "update", "credit_notes")
		assert.ErrorIs(t, create(t, db, billWithCredit("c1", n)), boom)
	})
	t.Run("read credit notes", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "credit_notes")
		repo := repository.NewRepo(db)
		_, err := repo.UnappliedCredits(ctx, "c1", t0)
		assert.ErrorIs(t, err, boom)
		_, err = repo.GetCreditNote(ctx, uuid.NewString())
		assert.ErrorIs(t, err, boom, "a failure that is not a missing row is not a 404")
		_, _, err = repo.ListCreditNotes(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("the credit notes page after the count", func(t *testing.T) {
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
		_, _, err := repo.ListCreditNotes(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})

	t.Run("lock", func(t *testing.T) {
		db := newDB(t)
		boom := errors.New("no lock")
		require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail-lock", func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "SELECT pg_advisory_xact_lock") {
				_ = tx.AddError(boom)
			}
		}))
		err := run(t, db, func(ctx context.Context) error { return repository.NewRepo(db).LockAccount(ctx, "c1") })
		assert.ErrorIs(t, err, boom)
	})
	t.Run("billed charges", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "bill_lines")
		_, err := repository.NewRepo(db).BilledCharges(ctx, []string{uuid.NewString()})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("bills", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "bills")
		repo := repository.NewRepo(db)
		_, err := repo.BillsOfPeriod(ctx, "c1", "2026-12")
		assert.ErrorIs(t, err, boom)
		_, err = repo.GetBill(ctx, uuid.NewString())
		assert.ErrorIs(t, err, boom, "a failure that is not a missing row is not a 404")
		_, _, err = repo.ListBills(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("lines of a bill", func(t *testing.T) {
		db := newDB(t)
		b := bill("c1", "2026-12", "EUR", uuid.NewString())
		require.NoError(t, create(t, db, b))
		boom := failOn(db, "query", "bill_lines")
		repo := repository.NewRepo(db)
		_, err := repo.GetBill(ctx, b.ID)
		assert.ErrorIs(t, err, boom)
		_, _, err = repo.ListBills(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("open credit balances", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "bills")
		_, err := repository.NewRepo(db).OpenCreditBalances(ctx, "c1", t0)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("carry a credit balance", func(t *testing.T) {
		db := newDB(t)
		final, n := finalBill("c1")
		require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
		require.NoError(t, create(t, db, final))
		boom := failOn(db, "update", "bills")
		next := bill("c1", "2027-01", "EUR", uuid.NewString())
		next.CarriedFrom = []string{final.ID}
		assert.ErrorIs(t, create(t, db, next), boom)
	})
	t.Run("the carried bills of a bill", func(t *testing.T) {
		db := newDB(t)
		b := bill("c1", "2026-12", "EUR", uuid.NewString())
		require.NoError(t, create(t, db, b))
		calls := 0
		boom := errors.New("carried failed")
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-third", func(tx *gorm.DB) {
			calls++
			if calls == 3 {
				_ = tx.AddError(boom)
			}
		}))
		_, err := repository.NewRepo(db).GetBill(ctx, b.ID)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("the page query after the count", func(t *testing.T) {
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
		_, _, err := repo.ListBills(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
}

func TestTerminationsAreRecordedOncePerItemAndReadByAccount(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	record := func(account string, at time.Time, by string, ended ...domain.Termination) {
		t.Helper()
		require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.RecordTerminations(ctx, account, ended, by) }))
	}
	first := domain.Termination{OrderID: "o1", ItemKey: "i1", At: t0}
	record("c1", t0, "term-1", first, domain.Termination{OrderID: "o1", ItemKey: "2", At: t0.Add(time.Hour)})
	record("c1", t0, "term-2", domain.Termination{OrderID: "o1", ItemKey: "i1", At: t0.Add(48 * time.Hour)})
	record("c2", t0, "term-3", domain.Termination{OrderID: "o9", ItemKey: "i1", At: t0})

	got, err := repo.Terminations(ctx, "c1")

	require.NoError(t, err)
	assert.Equal(t, []domain.Termination{
		{OrderID: "o1", ItemKey: "2", At: t0.Add(time.Hour), TerminationOrderID: "term-1"},
		{OrderID: "o1", ItemKey: "i1", At: t0, TerminationOrderID: "term-1"},
	}, got,
		"the first end date of an item stands; another account's items are not listed")
	none, err := repo.Terminations(ctx, "c3")
	require.NoError(t, err)
	assert.Empty(t, none)
}

// credit is an issued credit note of 6450 net + 1290 VAT for the charge (20 of 31 days of the
// 11998 charge of bill()).
func credit(account, chargeID string) domain.CreditNote {
	return domain.CreditNote{
		ID: uuid.NewString(), BillingAccountID: account, ChargeID: chargeID, OrderID: "o1", ItemID: "i1", OfferingID: "off-1",
		TerminationOrderID: "term-1", Description: "Credit for 20 of 31 unused days", Currency: "EUR", TerminatedAt: t0.Add(240 * time.Hour),
		PeriodStart: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), PeriodEnd: time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC),
		DaysInPeriod: 31, UnusedDays: 20, TaxRate: "0.2000", Net: 6450, Tax: 1290, Gross: 7740, ChargeGross: 11998,
		State: domain.CreditIssued, IssuedAt: t0.Add(250 * time.Hour),
	}
}

// billWithCredit is a bill of only the credit note's negative line.
func billWithCredit(account string, c domain.CreditNote) domain.Bill {
	return domain.Bill{
		ID: uuid.NewString(), BillingAccountID: account, Period: "2027-01",
		PeriodStart: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), PeriodEnd: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC),
		Currency: "EUR", Net: -c.Net, Tax: -c.Tax, Gross: -c.Gross, State: domain.StateNew, BillDate: t0.Add(900 * time.Hour),
		Lines: []domain.Line{{
			CreditNoteID: c.ID, Type: domain.TypeCredit, Description: c.Description, OrderID: "o1", ItemID: "i1", OfferingID: "off-1",
			Quantity: 1, Net: -c.Net, TaxRate: c.TaxRate, Tax: -c.Tax, Gross: -c.Gross, RatedAt: c.IssuedAt,
		}},
	}
}

func saveCredits(t *testing.T, db *gorm.DB, account string, notes []domain.CreditNote, settled ...domain.Termination) error {
	t.Helper()
	return run(t, db, func(ctx context.Context) error {
		return repository.NewRepo(db).SaveCredits(ctx, account, notes, settled, t0.Add(time.Hour))
	})
}

func TestCreditNotes_AreStoredOncePerChargeAndReadWithTheirBills(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	ch := uuid.NewString()
	billed := bill("c1", "2026-12", "EUR", ch)
	require.NoError(t, create(t, db, billed))
	n := credit("c1", ch)
	later := credit("c1", uuid.NewString()) // its charge is on no bill yet
	later.IssuedAt = n.IssuedAt.Add(time.Hour)
	other := credit("c2", uuid.NewString())

	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n, later}))
	require.NoError(t, saveCredits(t, db, "c2", []domain.CreditNote{other}))
	again := credit("c1", ch) // the same charge: a second credit note is not stored
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{again}))

	got, err := repo.GetCreditNote(ctx, n.ID)
	require.NoError(t, err)
	n.OriginalBillID = billed.ID
	assert.Equal(t, n, got, "linked to the bill that invoiced the credited charge")
	gotLater, err := repo.GetCreditNote(ctx, later.ID)
	require.NoError(t, err)
	assert.Empty(t, gotLater.OriginalBillID, "its charge is on no bill yet")
	_, err = repo.GetCreditNote(ctx, again.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "one credit note per charge")
	_, err = repo.GetCreditNote(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	list, total, err := repo.ListCreditNotes(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	require.Len(t, list, 2)
	assert.Equal(t, later.ID, list[0].ID, "newest first")
	page, _, err := repo.ListCreditNotes(ctx, "c1", 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, n.ID, page[0].ID)

	open, err := repo.UnappliedCredits(ctx, "c1", later.IssuedAt)
	require.NoError(t, err)
	require.Len(t, open, 1, "only the credits made before the end of the period")
	assert.Equal(t, n.ID, open[0].ID)
}

func TestCreditNotes_AreAppliedByTheBillThatCarriesTheirLine(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	n := credit("c1", uuid.NewString())
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
	b := billWithCredit("c1", n)

	require.NoError(t, create(t, db, b))

	got, err := repo.GetBill(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, pending(b), got, "the credit line is stored negative and read back as it was")
	applied, err := repo.GetCreditNote(ctx, n.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.CreditApplied, applied.State)
	assert.Equal(t, b.ID, applied.AppliedBillID)
	open, err := repo.UnappliedCredits(ctx, "c1", t0.Add(24*365*time.Hour))
	require.NoError(t, err)
	assert.Empty(t, open, "an applied credit is not offered again")

	assert.Error(t, create(t, db, billWithCredit("c1", n)), "a credit note is applied once: the second bill is refused and rolled back whole")
	var bills int64
	require.NoError(t, db.Raw("SELECT count(*) FROM bills").Scan(&bills).Error)
	assert.Equal(t, int64(1), bills)

	// Even with the first line gone, a credit that is not issued any more is not applied again.
	require.NoError(t, db.Exec("DELETE FROM bill_lines WHERE credit_note_id = ?", n.ID).Error)
	next := billWithCredit("c1", n)
	next.Period = "2027-02"
	assert.ErrorContains(t, create(t, db, next), "is not issued")
}

func TestCreditNotes_ABillCannotApplyACreditThatDoesNotExist(t *testing.T) {
	db := newDB(t)
	n := credit("c1", uuid.NewString())
	assert.Error(t, create(t, db, billWithCredit("c1", n)), "the foreign key refuses the line")
}

func TestBillTotalsMayBeNegativeAndPrepaidMayExceedGrossWhenCreditsOutweighTheCharges(t *testing.T) {
	db := newDB(t)
	n := credit("c1", uuid.NewString())
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
	b := bill("c1", "2027-01", "EUR", uuid.NewString())
	cl := billWithCredit("c1", n).Lines[0]
	b.Lines = append(b.Lines, cl)
	b.Net, b.Tax, b.Gross = b.Net+cl.Net, b.Tax+cl.Tax, b.Gross+cl.Gross // 4258, prepaid 11998

	require.NoError(t, create(t, db, b))

	got, err := repository.NewRepo(db).GetBill(context.Background(), b.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(-7740), got.AmountDue())
}

func TestCreditTablesRefuseWhatTheDomainNeverMakes(t *testing.T) {
	db := newDB(t)
	bad := map[string]func(c *domain.CreditNote){
		"gross is not net plus tax":            func(c *domain.CreditNote) { c.Gross++ },
		"no unused day":                        func(c *domain.CreditNote) { c.UnusedDays = 0 },
		"more unused days than the period has": func(c *domain.CreditNote) { c.UnusedDays = 32 },
		"a rate above 1":                       func(c *domain.CreditNote) { c.TaxRate = "1.5000" },
		"credit above the charge":              func(c *domain.CreditNote) { c.ChargeGross = c.Gross - 1 },
		"an unknown state":                     func(c *domain.CreditNote) { c.State = "void" },
		"applied without a bill":               func(c *domain.CreditNote) { c.State = domain.CreditApplied },
	}
	for name, mutate := range bad {
		c := credit("c1", uuid.NewString())
		mutate(&c)
		assert.Error(t, saveCredits(t, db, "c1", []domain.CreditNote{c}), name)
	}
	n := credit("c1", uuid.NewString())
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
	line := billWithCredit("c1", n)
	line.Lines[0].Prepaid = 1
	assert.Error(t, create(t, db, line), "a credit line is not prepaid")
	positive := billWithCredit("c1", n)
	positive.Lines[0].Net, positive.Lines[0].Tax, positive.Lines[0].Gross = 6450, 1290, 7740
	positive.Net, positive.Tax, positive.Gross = 6450, 1290, 7740
	assert.Error(t, create(t, db, positive), "a credit line is negative")
	chargeWithNote := bill("c1", "2027-01", "EUR", uuid.NewString())
	id := n.ID
	chargeWithNote.Lines[0].CreditNoteID = id
	assert.Error(t, create(t, db, chargeWithNote), "a charge line applies no credit note")
}

func TestSaveCredits_MarksTheTerminationsSettledOnceAndAReadSeesIt(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		return repo.RecordTerminations(ctx, "c1", []domain.Termination{{OrderID: "o1", ItemKey: "i1", At: t0}, {OrderID: "o1", ItemKey: "2", At: t0}}, "term-1")
	}))

	require.NoError(t, saveCredits(t, db, "c1", nil, domain.Termination{OrderID: "o1", ItemKey: "i1"}))
	var first time.Time
	require.NoError(t, db.Raw(`SELECT credit_settled_at FROM terminated_items WHERE item_key = 'i1'`).Scan(&first).Error)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		return repo.SaveCredits(ctx, "c1", nil, []domain.Termination{{OrderID: "o1", ItemKey: "i1"}}, t0.Add(100*time.Hour))
	}))
	var second time.Time
	require.NoError(t, db.Raw(`SELECT credit_settled_at FROM terminated_items WHERE item_key = 'i1'`).Scan(&second).Error)
	assert.Equal(t, first, second, "a termination keeps the time it was first settled")

	got, err := repo.Terminations(ctx, "c1")
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.False(t, got[0].CreditSettled, "item 2 is not settled")
	assert.Equal(t, "2", got[0].ItemKey)
	assert.True(t, got[1].CreditSettled)
}

// A termination recorded before migration 000006 has no settled time: the next run credits what is
// still unused.
func TestMigration6_LeavesEarlierTerminationsUnsettled(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 5))
	db := openDB(t, url)
	require.NoError(t, db.Exec(`INSERT INTO terminated_items (billing_account_id, order_id, item_key, terminated_at, termination_order_id) VALUES ('c1', 'o1', 'i1', now(), 't1')`).Error)
	require.NoError(t, repository.Migrate(url))

	got, err := repository.NewRepo(db).Terminations(context.Background(), "c1")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.False(t, got[0].CreditSettled)
}

func TestMigration6_DownRestoresTheNonNegativeSchemaAndTotalsTheRemainingLines(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	n := credit("c1", uuid.NewString())
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
	mixed := bill("c1", "2027-01", "EUR", uuid.NewString())
	cl := billWithCredit("c1", n).Lines[0]
	mixed.Lines = append(mixed.Lines, cl)
	mixed.Net, mixed.Tax, mixed.Gross = mixed.Net+cl.Net, mixed.Tax+cl.Tax, mixed.Gross+cl.Gross
	n2 := credit("c1", uuid.NewString())
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n2}))
	only := billWithCredit("c1", n2)
	only.Period = "2027-02"
	require.NoError(t, create(t, db, mixed, only))

	require.NoError(t, repository.Steps(url, -8))

	var bills []string
	require.NoError(t, db.Raw(`SELECT id FROM bills`).Scan(&bills).Error)
	require.Len(t, bills, 1, "a bill left with no line is gone")
	var gross, prepaid int64
	require.NoError(t, db.Raw(`SELECT gross_minor FROM bills`).Scan(&gross).Error)
	require.NoError(t, db.Raw(`SELECT prepaid_minor FROM bills`).Scan(&prepaid).Error)
	assert.Equal(t, int64(11998), gross, "the charge lines that remain, totalled again")
	assert.Equal(t, int64(11998), prepaid)
	require.NoError(t, repository.Migrate(url), "and up again")
}

// finalBill is a credit-only bill of December 2026 that owes the customer 77.40.
func finalBill(account string) (domain.Bill, domain.CreditNote) {
	n := credit(account, uuid.NewString())
	b := billWithCredit(account, n)
	b.Period, b.PeriodStart, b.PeriodEnd = "2026-12", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	return b, n
}

func TestCreditBalance_IsOpenUntilALaterBillTakesItOverOnce(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	final, n := finalBill("c1")
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
	require.NoError(t, create(t, db, final))
	other, n2 := finalBill("c2")
	require.NoError(t, saveCredits(t, db, "c2", []domain.CreditNote{n2}))
	require.NoError(t, create(t, db, other))
	jan := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	open, err := repo.OpenCreditBalances(ctx, "c1", jan)
	require.NoError(t, err)
	assert.Equal(t, []domain.CreditBalance{{BillID: final.ID, Currency: "EUR", Amount: 7740}}, open, "the account's own balance, in cents")
	early, err := repo.OpenCreditBalances(ctx, "c1", jan.Add(-time.Hour))
	require.NoError(t, err)
	assert.Empty(t, early, "a bill whose period has not ended is not carried to an earlier period")

	next := bill("c1", "2027-01", "EUR", uuid.NewString())
	next.PeriodStart, next.PeriodEnd = jan, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	next.Prepaid = 0
	next.Lines[0].Prepaid = 0
	next.CarriedCredit, next.CarriedFrom = 7740, []string{final.ID}
	require.NoError(t, create(t, db, next))

	got, err := repo.GetBill(ctx, next.ID)
	require.NoError(t, err)
	assert.Equal(t, pending(next), got, "the carried balance and its source are stored and read back")
	assert.Equal(t, int64(11998-7740), got.AmountDue())
	prior, err := repo.GetBill(ctx, final.ID)
	require.NoError(t, err)
	assert.Equal(t, next.ID, prior.CarriedTo)
	assert.Equal(t, int64(-7740), prior.AmountDue(), "the old bill still shows what it owed")
	open, err = repo.OpenCreditBalances(ctx, "c1", time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	assert.Empty(t, open, "taken over: not offered again")

	again := bill("c1", "2027-02", "EUR", uuid.NewString())
	again.CarriedCredit, again.CarriedFrom = 7740, []string{final.ID}
	assert.ErrorContains(t, create(t, db, again), "already carried", "a balance offsets one bill only")
	var bills int64
	require.NoError(t, db.Raw("SELECT count(*) FROM bills WHERE billing_account_id = 'c1'").Scan(&bills).Error)
	assert.Equal(t, int64(2), bills, "the refused run is rolled back whole")
	list, _, err := repo.ListBills(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.Len(t, list, 2)
}

func TestCreditBalance_ABillThatTakesOverMoreThanItAsksIsCarriedOnAgain(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	final, n := finalBill("c1")
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
	require.NoError(t, create(t, db, final))
	small := bill("c1", "2027-01", "EUR", uuid.NewString())
	small.PeriodStart, small.PeriodEnd = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	small.Prepaid, small.Lines[0].Prepaid = 0, 0
	small.CarriedCredit, small.CarriedFrom = 7740, []string{final.ID}
	small.Net, small.Tax, small.Gross = 1000, 200, 1200
	small.Lines[0].Net, small.Lines[0].Tax, small.Lines[0].Gross = 1000, 200, 1200
	small.CarriedCredit = 7740
	require.NoError(t, create(t, db, small))

	open, err := repo.OpenCreditBalances(ctx, "c1", time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC))

	require.NoError(t, err)
	assert.Equal(t, []domain.CreditBalance{{BillID: small.ID, Currency: "EUR", Amount: 7740 - 1200}}, open, "the rest of the balance is still the customer's")
}

func TestCreditBalance_TheTablesRefuseWhatTheDomainNeverMakes(t *testing.T) {
	db := newDB(t)
	require.NoError(t, create(t, db, bill("c1", "2026-12", "EUR", uuid.NewString())))
	assert.Error(t, db.Exec("UPDATE bills SET carried_credit_minor = -1").Error, "a carried credit is not negative")
	assert.Error(t, db.Exec("UPDATE bills SET carried_to_bill_id = id").Error, "a bill is not carried to itself")
}

func TestMigration7_DownDropsTheCarryAndKeepsTheBills(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	require.NoError(t, create(t, db, bill("c1", "2026-12", "EUR", uuid.NewString())))

	require.NoError(t, repository.Steps(url, -7))

	var n, cols int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM bills`).Scan(&n).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'bills' AND column_name LIKE 'carried%'`).Scan(&cols).Error)
	assert.Equal(t, int64(1), n)
	assert.Zero(t, cols)
	require.NoError(t, repository.Migrate(url), "and up again")
}

// The end-to-end carry test proves the selection and the per-account lock; this proves the two
// update-time backstops in CreateBills that hold when both are bypassed: the update only takes a
// balance nobody has taken (carried_to_bill_id IS NULL) and a source that was not taken is refused
// (RowsAffected != 1).
func TestCreateBills_TheCarryUpdateRefusesATakenOrUnknownBalanceAndKeepsTheFirstTaker(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	final, n := finalBill("c1")
	require.NoError(t, saveCredits(t, db, "c1", []domain.CreditNote{n}))
	require.NoError(t, create(t, db, final))
	first := bill("c1", "2027-01", "EUR", uuid.NewString())
	first.CarriedCredit, first.CarriedFrom = 7740, []string{final.ID}
	require.NoError(t, create(t, db, first))

	second := bill("c1", "2027-02", "EUR", uuid.NewString())
	second.CarriedCredit, second.CarriedFrom = 7740, []string{final.ID}
	assert.ErrorContains(t, create(t, db, second), "already carried", "a taken balance is not taken again")
	prior, err := repo.GetBill(ctx, final.ID)
	require.NoError(t, err)
	assert.Equal(t, first.ID, prior.CarriedTo, "the first taker keeps the balance: the update did not overwrite it")

	ghost := bill("c1", "2027-03", "EUR", uuid.NewString())
	ghost.CarriedCredit, ghost.CarriedFrom = 100, []string{uuid.NewString()}
	assert.ErrorContains(t, create(t, db, ghost), "already carried", "a source that matches no bill is refused, not silently ignored")
	var bills int64
	require.NoError(t, db.Raw("SELECT count(*) FROM bills WHERE id = ?", ghost.ID).Scan(&bills).Error)
	assert.Zero(t, bills, "the refused bill is rolled back")
}
