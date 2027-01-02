package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/quote/internal/adapter/repository"
	"tmf/services/quote/internal/core/domain"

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
	case "delete":
		err = db.Callback().Delete().Before("gorm:delete").Register("fail:delete:"+needle, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newCart(id string, version int, gross float64) domain.PricedCart {
	return domain.PricedCart{
		CartID: id, CustomerID: "cust-1", Version: version,
		Items:  []domain.Item{{ID: "i1", OfferingID: "off-1", Quantity: 2, UnitAmount: 15.99, Currency: "EUR"}},
		Totals: domain.Totals{Net: 31.98, Tax: 7.68, Gross: gross, TaxRate: 0.24, Currency: "EUR"},
	}
}

func newQuote(customer string, at time.Time) domain.Quote {
	q, err := domain.NewQuote(uuid.NewString(), newCart("cart-"+uuid.NewString(), 3, 39.66), at, 24*time.Hour)
	if err != nil {
		panic(err)
	}
	q.CustomerID = customer
	return q
}

func TestPricedCart_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	cart := newCart("cart-"+uuid.NewString(), 2, 39.66)
	require.NoError(t, repo.UpsertPricedCart(context.Background(), cart))

	got, err := repo.GetPricedCart(context.Background(), cart.CartID)

	require.NoError(t, err)
	assert.Equal(t, cart, got)
}

func TestPricedCart_ANewerVersionReplacesAnOlderOneNotTheOtherWayRound(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := "cart-" + uuid.NewString()
	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 2, 39.66)))

	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 3, 50)))
	got, err := repo.GetPricedCart(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Version)
	assert.InDelta(t, 50, got.Totals.Gross, 0.001)

	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 2, 39.66)), "an older redelivery is a no-op, not a failure")
	got, err = repo.GetPricedCart(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 3, got.Version)

	require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 3, 60)), "the same version is replaced (idempotent redelivery)")
	got, err = repo.GetPricedCart(ctx, id)
	require.NoError(t, err)
	assert.InDelta(t, 60, got.Totals.Gross, 0.001)
}

func TestPricedCart_WithoutItems(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	cart := newCart("cart-"+uuid.NewString(), 1, 0)
	cart.Items = nil
	require.NoError(t, repo.UpsertPricedCart(context.Background(), cart))

	got, err := repo.GetPricedCart(context.Background(), cart.CartID)

	require.NoError(t, err)
	assert.Empty(t, got.Items)
}

func TestPricedCart_Failures(t *testing.T) {
	ctx := context.Background()
	repo := repository.NewRepository(setupDB(t))
	_, err := repo.GetPricedCart(ctx, "no-such-cart")
	assert.ErrorIs(t, err, domain.ErrCartNotPriced)

	db := setupDB(t)
	failWhen(t, db, "create", "priced_carts")
	assert.ErrorIs(t, repository.NewRepository(db).UpsertPricedCart(ctx, newCart("c", 1, 1)), errInjected)

	db = setupDB(t)
	failWhen(t, db, "query", "priced_carts")
	_, err = repository.NewRepository(db).GetPricedCart(ctx, "c")
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrCartNotPriced)

	// A row whose items are not a JSON array cannot be read back.
	db = setupDB(t)
	id := "cart-" + uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO priced_carts (cart_id, version, items, net_amount, tax_amount, gross_amount, tax_rate)
		VALUES (?, 1, '{}', 0, 0, 0, 0)`, id).Error)
	_, err = repository.NewRepository(db).GetPricedCart(ctx, id)
	assert.ErrorContains(t, err, "decode stored items")
}

func TestQuote_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	q := newQuote("cust-"+uuid.NewString(), t0)
	require.NoError(t, repo.CreateQuote(context.Background(), q))

	got, err := repo.GetQuote(context.Background(), q.ID)

	require.NoError(t, err)
	assert.Equal(t, q.ID, got.ID)
	assert.Equal(t, q.CartID, got.CartID)
	assert.Equal(t, 3, got.CartVersion)
	assert.Equal(t, q.CustomerID, got.CustomerID)
	assert.Equal(t, domain.StateApproved, got.State)
	assert.Equal(t, q.Items, got.Items)
	assert.Equal(t, q.Totals, got.Totals)
	assert.WithinDuration(t, t0, got.CreatedAt, time.Second)
	assert.WithinDuration(t, t0.Add(24*time.Hour), got.ValidUntil, time.Second)
	assert.Nil(t, got.AcceptedAt)
}

// acceptedEvent builds the outbox event the use case passes to MarkAccepted.
func acceptedEvent(q domain.Quote) domain.OutboxEvent {
	return domain.AcceptedEvent(uuid.NewString(), q, t0)
}

func TestMarkAccepted_IsIdempotentAndKeepsTheFirstAcceptance(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	q := newQuote("c", t0)
	require.NoError(t, repo.CreateQuote(ctx, q))

	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0.Add(time.Hour), acceptedEvent))
	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0.Add(2*time.Hour), acceptedEvent))

	got, err := repo.GetQuote(ctx, q.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateAccepted, got.State)
	require.NotNil(t, got.AcceptedAt)
	assert.WithinDuration(t, t0.Add(time.Hour), *got.AcceptedAt, time.Second)

	assert.NoError(t, repo.MarkAccepted(ctx, uuid.NewString(), t0, acceptedEvent), "an unknown quote is not an error")
}

// The accept and its evt.quote.accepted row commit together, and only the accept that performed
// the transition queues the event.
func TestMarkAccepted_QueuesExactlyOneOutboxEventWithTheAcceptedSnapshot(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	q := newQuote("cust-outbox", t0)
	require.NoError(t, repo.CreateQuote(ctx, q))
	at := t0.Add(time.Hour)

	require.NoError(t, repo.MarkAccepted(ctx, q.ID, at, acceptedEvent))
	require.NoError(t, repo.MarkAccepted(ctx, q.ID, at.Add(time.Hour), acceptedEvent))

	var rows []repository.OutboxTable
	require.NoError(t, db.Where("payload->>'quoteId' = ?", q.ID).Find(&rows).Error)
	require.Len(t, rows, 1, "a repeated accept queues nothing")
	assert.Equal(t, domain.TopicQuoteAccepted, rows[0].Topic)
	assert.Equal(t, domain.OutboxStatusPending, rows[0].Status)
	assert.JSONEq(t, `{"quoteId":"`+q.ID+`","cartId":"`+q.CartID+`","cartVersion":3,"customerId":"cust-outbox",
		"acceptedAt":"2026-12-01T11:00:00Z","validUntil":"2026-12-02T10:00:00Z",
		"items":[{"id":"i1","offeringId":"off-1","quantity":2,"unitAmount":15.99,"currency":"EUR"}],
		"totals":{"net":31.98,"tax":7.68,"gross":39.66,"taxRate":0.24,"currency":"EUR"}}`, string(rows[0].Payload))

}

func TestCartVersions_KeepTheHighestVersion(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	id := "cart-" + uuid.NewString()

	v, err := repo.LatestCartVersion(ctx, id)
	require.NoError(t, err)
	assert.Zero(t, v, "an unknown cart has no version")

	require.NoError(t, repo.UpsertCartVersion(ctx, id, 2))
	require.NoError(t, repo.UpsertCartVersion(ctx, id, 4))
	require.NoError(t, repo.UpsertCartVersion(ctx, id, 3))
	v, err = repo.LatestCartVersion(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, 4, v, "a redelivered older event cannot lower the version")
}

func TestCartVersions_Failures(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "create", "cart_versions")
	assert.ErrorIs(t, repository.NewRepository(db).UpsertCartVersion(context.Background(), "c", 1), errInjected)

	db = setupDB(t)
	failWhen(t, db, "query", "cart_versions")
	_, err := repository.NewRepository(db).LatestCartVersion(context.Background(), "c")
	assert.ErrorIs(t, err, errInjected)
}

func TestPruneCartReplicas_RemovesOnlyRowsOlderThanTheCutoff(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	old, fresh := "old-"+uuid.NewString(), "fresh-"+uuid.NewString()
	for _, id := range []string{old, fresh} {
		require.NoError(t, repo.UpsertPricedCart(ctx, newCart(id, 1, 39.66)))
		require.NoError(t, repo.UpsertCartVersion(ctx, id, 1))
	}
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, db.Exec("UPDATE priced_carts SET updated_at = ? WHERE cart_id = ?", ancient, old).Error)
	require.NoError(t, db.Exec("UPDATE cart_versions SET updated_at = ? WHERE cart_id = ?", ancient, old).Error)

	removed, err := repo.PruneCartReplicas(ctx, ancient.AddDate(1, 0, 0))

	require.NoError(t, err)
	assert.EqualValues(t, 2, removed, "the old cart's priced row and version row")
	_, err = repo.GetPricedCart(ctx, old)
	assert.ErrorIs(t, err, domain.ErrCartNotPriced)
	v, _ := repo.LatestCartVersion(ctx, old)
	assert.Zero(t, v)
	_, err = repo.GetPricedCart(ctx, fresh)
	assert.NoError(t, err)
	v, _ = repo.LatestCartVersion(ctx, fresh)
	assert.Equal(t, 1, v)
}

func TestPruneCartReplicas_Failures(t *testing.T) {
	for _, table := range []string{"priced_carts", "cart_versions"} {
		t.Run(table, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, "delete", table)
			removed, err := repository.NewRepository(db).PruneCartReplicas(context.Background(), t0)
			assert.ErrorIs(t, err, errInjected)
			assert.Zero(t, removed)
		})
	}
}

func TestQuote_WritesAuditTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	q := newQuote("c", t0)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repo.CreateQuote(ctx, q))
	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0, acceptedEvent))
	q2 := newQuote("c", t0)
	require.NoError(t, repo.CreateQuote(context.Background(), q2))

	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE action = 'U' AND new_data->>'id' = ?", q.ID).Scan(&user).Error)
	assert.Equal(t, "alice", user)
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", q2.ID).Scan(&user).Error)
	assert.Equal(t, "system.quote", user)
}

func TestQuote_WriteFailures(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct{ kind, needle string }{
		"set_config": {"raw", "set_config"},
		"insert":     {"create", "quotes"},
	} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, tc.kind, tc.needle)
			assert.ErrorIs(t, repository.NewRepository(db).CreateQuote(ctx, newQuote("c", t0)), errInjected)
		})
	}
	t.Run("accept", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "quotes")
		assert.ErrorIs(t, repository.NewRepository(db).MarkAccepted(ctx, uuid.NewString(), t0, acceptedEvent), errInjected)
	})
	// The event write and the accepted-quote re-read are part of the same transaction: a failure
	// of either fails the accept, and the quote stays approved.
	for name, kind := range map[string]string{"outbox insert": "create", "re-read": "query"} {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db)
			q := newQuote("c", t0)
			require.NoError(t, repo.CreateQuote(ctx, q))
			needle := "outbox_events"
			if kind == "query" {
				needle = "quotes"
			}
			failWhen(t, db, kind, needle)
			assert.ErrorIs(t, repo.MarkAccepted(ctx, q.ID, t0, acceptedEvent), errInjected)
			var state string
			require.NoError(t, setupDB(t).Raw("SELECT state FROM quotes WHERE id = ?", q.ID).Scan(&state).Error)
			assert.Equal(t, domain.StateApproved, state, "the accept rolled back with the failed event write")
		})
	}
}

func TestGetQuote(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)

	_, err := repo.GetQuote(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO quotes (id, cart_id, cart_version, state, items, net_amount, tax_amount, gross_amount, tax_rate, valid_until)
		VALUES (?, 'c', 1, 'approved', '{}', 0, 0, 0, 0, now())`, id).Error)
	t.Cleanup(func() { _ = db.Exec("DELETE FROM quotes WHERE id = ?", id).Error }) // the database is shared: keep list tests clean
	_, err = repo.GetQuote(context.Background(), id)
	assert.ErrorContains(t, err, "decode stored items")

	failWhen(t, db, "query", "quotes")
	_, err = repo.GetQuote(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestListQuotes_FiltersByCustomerNewestFirstAndPages(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	mine, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	old, mid, recent := newQuote(mine, t0), newQuote(mine, t0.Add(time.Hour)), newQuote(mine, t0.Add(2*time.Hour))
	for _, q := range []domain.Quote{old, recent, mid, newQuote(other, t0)} {
		require.NoError(t, repo.CreateQuote(ctx, q))
	}

	got, err := repo.ListQuotes(ctx, mine, 0, 10)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, []string{recent.ID, mid.ID, old.ID}, []string{got[0].ID, got[1].ID, got[2].ID})

	got, err = repo.ListQuotes(ctx, mine, 1, 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, mid.ID, got[0].ID)

	all, err := repo.ListQuotes(ctx, "", 0, 500)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(all), 4, "no customer filter lists everybody's quotes")
}

func TestListQuotes_Failures(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "query", "quotes")
	_, err := repository.NewRepository(db).ListQuotes(context.Background(), "", 0, 10)
	assert.ErrorIs(t, err, errInjected)

	db = setupDB(t)
	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO quotes (id, cart_id, cart_version, customer_id, state, items, net_amount, tax_amount, gross_amount, tax_rate, valid_until)
		VALUES (?, 'c', 1, ?, 'approved', '{}', 0, 0, 0, 0, now())`, id, "bad-"+id).Error)
	t.Cleanup(func() { _ = db.Exec("DELETE FROM quotes WHERE id = ?", id).Error })
	_, err = repository.NewRepository(db).ListQuotes(context.Background(), "bad-"+id, 0, 10)
	assert.ErrorContains(t, err, "decode stored items")
}

func TestMarkAccepted_ACorruptStoredQuoteFailsTheAcceptAndRollsBack(t *testing.T) {
	db := setupDB(t)
	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO quotes (id, cart_id, cart_version, state, items, net_amount, tax_amount, gross_amount, tax_rate, valid_until)
		VALUES (?, 'c', 1, 'approved', '{}', 0, 0, 0, 0, now())`, id).Error)
	t.Cleanup(func() { _ = db.Exec("DELETE FROM quotes WHERE id = ?", id).Error })

	err := repository.NewRepository(db).MarkAccepted(context.Background(), id, t0, acceptedEvent)

	assert.ErrorContains(t, err, "decode stored items")
	var state string
	require.NoError(t, db.Raw("SELECT state FROM quotes WHERE id = ?", id).Scan(&state).Error)
	assert.Equal(t, domain.StateApproved, state)
}

func TestMarkClosed_RejectsOrCancelsOnlyAnApprovedQuote(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	for _, state := range []string{domain.StateRejected, domain.StateCancelled} {
		q := newQuote("c", t0)
		require.NoError(t, repo.CreateQuote(ctx, q))

		require.NoError(t, repo.MarkClosed(ctx, q.ID, state, t0.Add(time.Hour)))
		got, err := repo.GetQuote(ctx, q.ID)
		require.NoError(t, err)
		assert.Equal(t, state, got.State)
		assert.Nil(t, got.AcceptedAt)

		other := domain.StateRejected
		if state == other {
			other = domain.StateCancelled
		}
		require.NoError(t, repo.MarkClosed(ctx, q.ID, other, t0.Add(2*time.Hour)), "a quote that is no longer approved is left alone")
		got, _ = repo.GetQuote(ctx, q.ID)
		assert.Equal(t, state, got.State)
	}

	accepted := newQuote("c", t0)
	require.NoError(t, repo.CreateQuote(ctx, accepted))
	require.NoError(t, repo.MarkAccepted(ctx, accepted.ID, t0, acceptedEvent))
	require.NoError(t, repo.MarkClosed(ctx, accepted.ID, domain.StateRejected, t0))
	got, _ := repo.GetQuote(ctx, accepted.ID)
	assert.Equal(t, domain.StateAccepted, got.State, "an accepted quote cannot be rejected")

	assert.NoError(t, repo.MarkClosed(ctx, uuid.NewString(), domain.StateRejected, t0), "an unknown quote is not an error")
}

func TestMarkClosed_WritesAuditTheActingUserAndFails(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	q := newQuote("c", t0)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	require.NoError(t, repo.CreateQuote(ctx, q))
	require.NoError(t, repo.MarkClosed(ctx, q.ID, domain.StateRejected, t0))
	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE action = 'U' AND new_data->>'id' = ?", q.ID).Scan(&user).Error)
	assert.Equal(t, "bob", user)

	failing := setupDB(t)
	failWhen(t, failing, "update", "quotes")
	assert.ErrorIs(t, repository.NewRepository(failing).MarkClosed(context.Background(), q.ID, domain.StateRejected, t0), errInjected)
}

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(status string, at time.Time) string {
		id := uuid.NewString()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: id, Topic: domain.TopicQuoteAccepted, Payload: []byte(`{}`), Status: status, CreatedAt: at,
		}).Error)
		return id
	}
	oldPublished := mk(domain.OutboxStatusPublished, ancient)
	oldPending := mk(domain.OutboxStatusPending, ancient)
	freshPublished := mk(domain.OutboxStatusPublished, time.Now())

	removed, err := repo.PruneOutbox(ctx, ancient.AddDate(1, 0, 0))

	require.NoError(t, err)
	assert.GreaterOrEqual(t, removed, int64(1), "other tests' ancient published rows may go too")
	var left []string
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("id IN ?", []string{oldPublished, oldPending, freshPublished}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []string{oldPending, freshPublished}, left, "a PENDING row is never pruned, nor a recent published one")
}

func TestPruneOutbox_Failure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "delete", "outbox_events")
	removed, err := repository.NewRepository(db).PruneOutbox(context.Background(), t0)
	assert.ErrorIs(t, err, errInjected)
	assert.Zero(t, removed)
}

func withFee(c domain.PricedCart) domain.PricedCart {
	c.Items[0].OneTime = &domain.OneTimeFee{UnitAmount: 99, TaxRate: 0.24, Net: 198, Tax: 47.52}
	c.Totals.OneTime = &domain.OneTimeTotal{Net: 198, Tax: 47.52, Gross: 245.52, TaxRate: 0.24}
	return c
}

func TestOneTimeFee_SurvivesTheReplicaTheQuoteAndTheAcceptedEvent(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	cart := withFee(newCart("cart-"+uuid.NewString(), 2, 39.66))
	require.NoError(t, repo.UpsertPricedCart(ctx, cart))
	got, err := repo.GetPricedCart(ctx, cart.CartID)
	require.NoError(t, err)
	assert.Equal(t, cart, got)

	// Repriced without a fee: the replica loses it.
	plain := newCart(cart.CartID, 3, 39.66)
	require.NoError(t, repo.UpsertPricedCart(ctx, plain))
	got, err = repo.GetPricedCart(ctx, cart.CartID)
	require.NoError(t, err)
	assert.Nil(t, got.Totals.OneTime)
	assert.Nil(t, got.Items[0].OneTime)

	q, err := domain.NewQuote(uuid.NewString(), cart, t0, time.Hour)
	require.NoError(t, err)
	require.NoError(t, repo.CreateQuote(ctx, q))
	stored, err := repo.GetQuote(ctx, q.ID)
	require.NoError(t, err)
	assert.Equal(t, q.Totals, stored.Totals)
	assert.Equal(t, q.Items, stored.Items)

	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0, acceptedEvent))
	var payload string
	require.NoError(t, db.Raw("SELECT payload::text FROM outbox_events WHERE payload->>'quoteId' = ?", q.ID).Scan(&payload).Error)
	assert.Contains(t, payload, `"oneTime"`)
	assert.Contains(t, payload, "245.52")
}

// The alterations live in the items JSON, so they survive the replica, the quote and the accepted event.
func TestPriceAlteration_SurvivesTheReplicaTheQuoteAndTheAcceptedEvent(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	cart := newCart("cart-"+uuid.NewString(), 2, 39.66)
	cart.Items[0].PriceAlterations = []domain.PriceAlteration{
		{Name: "Summer", PriceType: "recurring", Price: domain.AlterationPrice{DutyFreeAmount: domain.Money{Unit: "EUR", Value: -1.01}}}}
	require.NoError(t, repo.UpsertPricedCart(ctx, cart))
	got, err := repo.GetPricedCart(ctx, cart.CartID)
	require.NoError(t, err)
	assert.Equal(t, cart, got)

	q, err := domain.NewQuote(uuid.NewString(), got, t0, time.Hour)
	require.NoError(t, err)
	require.NoError(t, repo.CreateQuote(ctx, q))
	stored, err := repo.GetQuote(ctx, q.ID)
	require.NoError(t, err)
	assert.Equal(t, q.Items, stored.Items)

	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0, acceptedEvent))
	var payload string
	require.NoError(t, db.Raw("SELECT payload::text FROM outbox_events WHERE payload->>'quoteId' = ?", q.ID).Scan(&payload).Error)
	assert.Contains(t, payload, `"priceAlteration"`)
	assert.Contains(t, payload, "-1.01")
}

// A stored one-time total that is not an object cannot be read back (a replica row or a quote).
func TestOneTimeFee_ACorruptStoredTotalCannotBeReadBack(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	cart := "cart-" + uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO priced_carts (cart_id, version, items, net_amount, tax_amount, gross_amount, tax_rate, one_time)
		VALUES (?, 1, '[]', 0, 0, 0, 0, '[]')`, cart).Error)
	_, err := repo.GetPricedCart(ctx, cart)
	assert.ErrorContains(t, err, "decode stored one-time total")

	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO quotes (id, cart_id, cart_version, state, items, net_amount, tax_amount, gross_amount, tax_rate, valid_until, one_time)
		VALUES (?, 'c', 1, 'approved', '[]', 0, 0, 0, 0, now(), '[]')`, id).Error)
	t.Cleanup(func() { _ = db.Exec("DELETE FROM quotes WHERE id = ?", id).Error })
	_, err = repo.GetQuote(ctx, id)
	assert.ErrorContains(t, err, "decode stored one-time total")
}

// The per-item VAT rate lives in the items JSON (no column, so no migration or default): it
// survives the replica, the quote and the accepted event; a quote stored before it existed has none
// and keeps reading, and being accepted, as unknown rather than a 0% rate.
func TestItemTaxRate_SurvivesAndAnOlderQuoteStaysUnknown(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	rate := 0.24
	cart := newCart("cart-"+uuid.NewString(), 2, 39.66)
	cart.Items[0].TaxRate = &rate
	require.NoError(t, repo.UpsertPricedCart(ctx, cart))
	got, err := repo.GetPricedCart(ctx, cart.CartID)
	require.NoError(t, err)
	assert.Equal(t, cart, got)

	q, err := domain.NewQuote(uuid.NewString(), cart, t0, time.Hour)
	require.NoError(t, err)
	require.NoError(t, repo.CreateQuote(ctx, q))
	require.NoError(t, repo.MarkAccepted(ctx, q.ID, t0, acceptedEvent))
	var payload string
	require.NoError(t, db.Raw("SELECT payload::text FROM outbox_events WHERE payload->>'quoteId' = ?", q.ID).Scan(&payload).Error)
	assert.Contains(t, payload, `"taxRate": 0.24`)

	old := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO quotes (id, cart_id, cart_version, customer_id, state, items, net_amount, tax_amount, gross_amount, tax_rate, valid_until)
		VALUES (?, 'c', 1, 'u', 'approved', '[{"id":"i","offeringId":"o","quantity":1,"unitAmount":10,"currency":"EUR"}]', 10, 2.4, 12.4, 0.24, now() + interval '1 hour')`, old).Error)
	t.Cleanup(func() { _ = db.Exec("DELETE FROM quotes WHERE id = ?", old).Error })
	stored, err := repo.GetQuote(ctx, old)
	require.NoError(t, err)
	assert.Nil(t, stored.Items[0].TaxRate)
	require.NoError(t, repo.MarkAccepted(ctx, old, t0, acceptedEvent))
	require.NoError(t, db.Raw("SELECT payload::text FROM outbox_events WHERE payload->>'quoteId' = ?", old).Scan(&payload).Error)
	var evt struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal([]byte(payload), &evt))
	require.Len(t, evt.Items, 1)
	assert.NotContains(t, evt.Items[0], "taxRate", "an older quote is not given a 0% rate")
}
