package repository_test

import (
	"context"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/pricing/internal/adapter/repository"
	"tmf/services/pricing/internal/core/domain"
)

var (
	dataPrice = domain.UsagePrice{UsageType: "data-mb", UnitAmount: "0.000500", Currency: "EUR", TaxCategory: "reduced"}
	smsPrice  = domain.UsagePrice{UsageType: "sms", UnitAmount: "0.100000", Currency: "EUR"}
)

func usagePriceOf(t *testing.T, repo interface {
	GetUsagePrice(context.Context, string, string) (domain.UsagePrice, bool, error)
}, offering, usageType string) (domain.UsagePrice, bool) {
	t.Helper()
	p, found, err := repo.GetUsagePrice(context.Background(), offering, usageType)
	require.NoError(t, err)
	return p, found
}

func TestUsagePrices_StoredPerTypeExactlyAndReplacedAsASet(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	o := uuid.NewString()

	require.NoError(t, repo.UpsertUsagePrices(ctx, o, []domain.UsagePrice{dataPrice, smsPrice}, t1))
	got, found := usagePriceOf(t, repo, o, "data-mb")
	assert.True(t, found)
	assert.Equal(t, dataPrice, got, "the unit amount is stored as the exact decimal")
	got, _ = usagePriceOf(t, repo, o, "sms")
	assert.Equal(t, smsPrice, got)
	_, found = usagePriceOf(t, repo, o, "voice")
	assert.False(t, found)
	_, found = usagePriceOf(t, repo, uuid.NewString(), "sms")
	assert.False(t, found, "another offering")

	// A newer event replaces the whole set: sms is gone.
	require.NoError(t, repo.UpsertUsagePrices(ctx, o, []domain.UsagePrice{dataPrice}, t2))
	_, found = usagePriceOf(t, repo, o, "sms")
	assert.False(t, found)

	// An older or repeated event changes nothing.
	require.NoError(t, repo.UpsertUsagePrices(ctx, o, []domain.UsagePrice{smsPrice}, t1))
	require.NoError(t, repo.UpsertUsagePrices(ctx, o, []domain.UsagePrice{smsPrice}, t2))
	_, found = usagePriceOf(t, repo, o, "sms")
	assert.False(t, found)

	// A newer event without usage prices clears them.
	require.NoError(t, repo.UpsertUsagePrices(ctx, o, nil, t3))
	_, found = usagePriceOf(t, repo, o, "data-mb")
	assert.False(t, found)
}

func TestUsagePrices_RemoveLeavesATombstoneThatANewerEventLifts(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ctx := context.Background()
	o, never := uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.UpsertUsagePrices(ctx, o, []domain.UsagePrice{dataPrice}, t1))
	require.NoError(t, repo.RemoveUsagePrices(ctx, o, t2))
	_, found := usagePriceOf(t, repo, o, "data-mb")
	assert.False(t, found, "a deleted offering answers no usage price")
	require.NoError(t, repo.UpsertUsagePrices(ctx, o, []domain.UsagePrice{dataPrice}, t1))
	_, found = usagePriceOf(t, repo, o, "data-mb")
	assert.False(t, found, "an update older than the delete must not bring it back")
	require.NoError(t, repo.UpsertUsagePrices(ctx, o, []domain.UsagePrice{dataPrice}, t3))
	_, found = usagePriceOf(t, repo, o, "data-mb")
	assert.True(t, found, "a newer update re-creates it")
	require.NoError(t, repo.RemoveUsagePrices(ctx, o, t2))
	_, found = usagePriceOf(t, repo, o, "data-mb")
	assert.True(t, found, "a delete older than the row is ignored")

	require.NoError(t, repo.RemoveUsagePrices(ctx, never, t2))
	require.NoError(t, repo.UpsertUsagePrices(ctx, never, []domain.UsagePrice{dataPrice}, t1))
	_, found = usagePriceOf(t, repo, never, "data-mb")
	assert.False(t, found, "an unknown offering's delete leaves a tombstone too")
}

func TestUsagePrices_Failures(t *testing.T) {
	ctx := context.Background()
	id := uuid.NewString()

	t.Run("upsert: write fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "usage_prices")
		assert.ErrorIs(t, repository.NewRepository(db).UpsertUsagePrices(ctx, id, nil, t1), errInjected)
	})
	t.Run("remove: write fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "usage_prices")
		assert.ErrorIs(t, repository.NewRepository(db).RemoveUsagePrices(ctx, id, t1), errInjected)
	})
	t.Run("upsert: not a uuid", func(t *testing.T) {
		assert.Error(t, repository.NewRepository(setupDB(t)).UpsertUsagePrices(ctx, "nope", nil, t1))
	})
	t.Run("get: read fails", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "usage_prices")
		_, _, err := repository.NewRepository(db).GetUsagePrice(ctx, id, "sms")
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("get: unreadable prices", func(t *testing.T) {
		db := setupDB(t)
		require.NoError(t, db.Exec(`INSERT INTO usage_prices (offering_id, prices, source_updated_at) VALUES (?, '{"a":1}', now())`, id).Error)
		_, _, err := repository.NewRepository(db).GetUsagePrice(ctx, id, "sms")
		assert.ErrorContains(t, err, "unreadable usage prices")
	})
}

func TestUsagePrices_WritesAreAudited(t *testing.T) {
	db := setupDB(t)
	o := uuid.NewString()
	require.NoError(t, repository.NewRepository(db).UpsertUsagePrices(context.Background(), o, []domain.UsagePrice{dataPrice}, t1))
	var user string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'usage_prices' AND new_data->>'offering_id' = ?`, o).Scan(&user).Error)
	assert.Equal(t, "system.pricing", user)
}

// Migration 000008 is an expand step: it goes down (dropping the replica, LOSSY) and up again, and
// the rest of the schema keeps working in between.
func TestMigration000008_DownAndUpAgain(t *testing.T) {
	db := setupDB(t)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", testDBURL())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	exists := func() bool {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'usage_prices'`).Scan(&n).Error)
		return n == 1
	}
	require.True(t, exists())
	t.Cleanup(func() { _ = m.Up() })
	require.NoError(t, m.Migrate(11), "past the audit lookup indexes (000012 to 000017), which these steps do not cover")

	require.NoError(t, m.Steps(-4), "000011, 000010, 000009 and 000008 down")
	assert.False(t, exists(), "the down file drops the table")
	var one int
	require.NoError(t, db.Raw(`SELECT 1 FROM price_lookup LIMIT 1`).Scan(&one).Error, "the other replicas are untouched")

	require.NoError(t, m.Steps(4), "000008, 000009, 000010 and 000011 up again")
	assert.True(t, exists(), "and up again")
}

// Migration 000011 adds the customer's country: its down file drops the column (LOSSY) and the
// tier replica keeps working without it, as an older image sees it.
func TestMigration000011_DownAndUpAgain(t *testing.T) {
	db := setupDB(t)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", testDBURL())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	hasCountry := func() bool {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'customer_tiers' AND column_name = 'country'`).Scan(&n).Error)
		return n == 1
	}
	require.True(t, hasCountry())
	t.Cleanup(func() { _ = m.Up() })
	require.NoError(t, m.Migrate(11), "past the audit lookup indexes (000012 to 000017), which these steps do not cover")
	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO customer_tiers (id, tier, source_updated_at) VALUES (?, 'VIP', now())`, id).Error)
	var country string
	require.NoError(t, db.Raw(`SELECT country FROM customer_tiers WHERE id = ?`, id).Scan(&country).Error)
	assert.Empty(t, country, "a row written without a country (an older image) has none")

	require.NoError(t, m.Steps(-1), "000011 down")
	assert.False(t, hasCountry())
	var tier string
	require.NoError(t, db.Raw(`SELECT tier FROM customer_tiers WHERE id = ?`, id).Scan(&tier).Error, "the tier survives")
	assert.Equal(t, "VIP", tier)

	require.NoError(t, m.Steps(1), "000011 up again")
	assert.True(t, hasCountry())
}
