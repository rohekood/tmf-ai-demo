package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/core/domain"
)

var c0 = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

func spec(id string, at time.Time) domain.ServiceSpec {
	return domain.ServiceSpec{
		ID: id, Type: domain.TypeCFS, LifecycleStatus: "Active", LastUpdate: at,
		Dependencies: []string{"RFS_" + id}, Offerings: []string{"PO_" + id}, Characteristics: []string{"ProfileID"},
	}
}

// ruleFor loads the replica and resolves the offering PO_<id>.
func lookup(t *testing.T, store interface {
	LoadCatalog(context.Context) (domain.Catalog, error)
}, offering string) (domain.Rule, bool) {
	t.Helper()
	c, err := store.LoadCatalog(context.Background())
	require.NoError(t, err)
	return c.RuleFor(offering)
}

func TestCatalogStore_RoundTripsASpecification(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	id := "RT_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(context.Background(), spec(id, c0)))
	require.NoError(t, store.UpsertSpecification(context.Background(),
		domain.ServiceSpec{ID: "RFS_" + id, Type: domain.TypeRFS, LifecycleStatus: "Launched", LastUpdate: c0}))

	rule, ok := lookup(t, store, "PO_"+id)

	require.True(t, ok)
	assert.Equal(t, domain.ServiceRef{ID: id, Type: domain.TypeCFS}, rule.Service)
	assert.Equal(t, []domain.ServiceRef{{ID: "RFS_" + id, Type: domain.TypeRFS}}, rule.RFS)
	assert.Equal(t, []string{"ProfileID"}, rule.Characteristics)
}

func TestCatalogStore_ASpecificationWithNoListsIsStored(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	id := "BARE_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(context.Background(),
		domain.ServiceSpec{ID: id, Type: domain.TypeRFS, LifecycleStatus: "Active", Offerings: []string{"PO_" + id}, LastUpdate: c0}))

	_, ok := lookup(t, store, "PO_"+id)
	assert.True(t, ok)
}

// Events are at-least-once and unordered: the catalog's lastUpdate decides.
func TestCatalogStore_AnOlderUpdateDoesNotOverwriteANewerOne(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	id := "ORD_" + uuid.NewString()
	newer := spec(id, c0.Add(time.Hour))
	newer.LifecycleStatus = "Retired"
	older := spec(id, c0)

	require.NoError(t, store.UpsertSpecification(ctx, newer))
	require.NoError(t, store.UpsertSpecification(ctx, older))
	_, ok := lookup(t, store, "PO_"+id)
	assert.False(t, ok, "the retired version (newer) is the one kept")

	revived := spec(id, c0.Add(2*time.Hour))
	require.NoError(t, store.UpsertSpecification(ctx, revived))
	require.NoError(t, store.UpsertSpecification(ctx, revived), "a redelivery rewrites the same values")
	require.NoError(t, store.UpsertSpecification(ctx, domain.ServiceSpec{ID: "RFS_" + id, Type: domain.TypeRFS, LifecycleStatus: "Active", LastUpdate: c0}))
	_, ok = lookup(t, store, "PO_"+id)
	assert.True(t, ok)
}

func TestCatalogStore_ADeleteIsOrderedAgainstUpdates(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	id := "DEL_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(ctx, domain.ServiceSpec{ID: "RFS_" + id, Type: domain.TypeRFS, LifecycleStatus: "Active", LastUpdate: c0}))
	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))
	_, ok := lookup(t, store, "PO_"+id)
	require.True(t, ok)

	require.NoError(t, store.RemoveSpecification(ctx, id, c0.Add(time.Hour)))
	_, ok = lookup(t, store, "PO_"+id)
	assert.False(t, ok, "deleted")

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0.Add(30*time.Minute))))
	_, ok = lookup(t, store, "PO_"+id)
	assert.False(t, ok, "an update older than the delete does not bring it back")

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0.Add(2*time.Hour))))
	_, ok = lookup(t, store, "PO_"+id)
	assert.True(t, ok, "an update newer than the delete is a re-create")

	require.NoError(t, store.RemoveSpecification(ctx, id, c0))
	_, ok = lookup(t, store, "PO_"+id)
	assert.True(t, ok, "a delete older than the stored version is ignored")
}

func TestCatalogStore_ADeleteForAnUnknownSpecificationLeavesATombstone(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	id := "TOMB_" + uuid.NewString()
	require.NoError(t, store.RemoveSpecification(ctx, id, c0.Add(time.Hour)))
	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))

	var n int64
	require.NoError(t, db.Table("catalog_service_specifications").Where("id = ? AND deleted_at IS NOT NULL", id).Count(&n).Error)
	assert.EqualValues(t, 1, n)
}

// A resync tombstone is an inference, stamped at the replica's own lastUpdate: the next listing
// that carries the specification (same lastUpdate) proves it wrong and revives it.
func TestCatalogStore_AResyncTombstonedSpecificationIsRevivedByTheNextListing(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	id := "RS_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(ctx, domain.ServiceSpec{ID: "RFS_" + id, Type: domain.TypeRFS, LifecycleStatus: "Active", LastUpdate: c0}))
	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))

	require.NoError(t, store.TombstoneAbsentSpecification(ctx, id, c0))
	_, ok := lookup(t, store, "PO_"+id)
	require.False(t, ok, "tombstoned")

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))
	_, ok = lookup(t, store, "PO_"+id)
	assert.True(t, ok, "a listing with the same lastUpdate revives a resync tombstone")
	var src string
	require.NoError(t, db.Raw("SELECT tombstone_source FROM catalog_service_specifications WHERE id = ?", id).Scan(&src).Error)
	assert.Equal(t, "event", src, "a revived row carries the default source again")
}

func TestCatalogStore_AnOlderListingDoesNotReviveAResyncTombstone(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	id := "RSO_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(ctx, domain.ServiceSpec{ID: "RFS_" + id, Type: domain.TypeRFS, LifecycleStatus: "Active", LastUpdate: c0}))
	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0.Add(time.Hour))))
	require.NoError(t, store.TombstoneAbsentSpecification(ctx, id, c0.Add(time.Hour)))

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))
	_, ok := lookup(t, store, "PO_"+id)
	assert.False(t, ok, "a version older than the tombstone's stamp stays out")
}

// A delete event is authoritative: a listing that is not newer than the delete does not undo it.
func TestCatalogStore_ADeleteEventTombstoneIsNotRevivedByAnOlderOrEqualListing(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	id := "EV_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(ctx, domain.ServiceSpec{ID: "RFS_" + id, Type: domain.TypeRFS, LifecycleStatus: "Active", LastUpdate: c0}))
	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))
	require.NoError(t, store.RemoveSpecification(ctx, id, c0.Add(time.Hour)))

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))
	_, ok := lookup(t, store, "PO_"+id)
	assert.False(t, ok, "an older listing does not revive a delete event")
	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0.Add(time.Hour))))
	_, ok = lookup(t, store, "PO_"+id)
	assert.False(t, ok, "nor does one stamped at the delete's own time (the delete wins a tie)")

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0.Add(2*time.Hour))))
	_, ok = lookup(t, store, "PO_"+id)
	assert.True(t, ok, "a newer real update revives it")
}

func TestCatalogStore_ANewerUpdateRevivesAResyncTombstone(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	id := "RSN_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(ctx, domain.ServiceSpec{ID: "RFS_" + id, Type: domain.TypeRFS, LifecycleStatus: "Active", LastUpdate: c0}))
	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))
	require.NoError(t, store.TombstoneAbsentSpecification(ctx, id, c0))

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0.Add(time.Hour))))
	_, ok := lookup(t, store, "PO_"+id)
	assert.True(t, ok)
}

func TestCatalogStore_AResyncTombstoneNeverOverwritesADeleteEventOrANewerVersion(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()
	source := func(id string) string {
		var src string
		require.NoError(t, db.Raw("SELECT tombstone_source FROM catalog_service_specifications WHERE id = ?", id).Scan(&src).Error)
		return src
	}

	deleted := "RSD_" + uuid.NewString()
	require.NoError(t, store.RemoveSpecification(ctx, deleted, c0))
	require.NoError(t, store.TombstoneAbsentSpecification(ctx, deleted, c0.Add(time.Hour)))
	assert.Equal(t, "event", source(deleted), "the event's tombstone stays authoritative")

	newer := "RSV_" + uuid.NewString()
	require.NoError(t, store.UpsertSpecification(ctx, spec(newer, c0.Add(time.Hour))))
	require.NoError(t, store.TombstoneAbsentSpecification(ctx, newer, c0))
	var n int64
	require.NoError(t, db.Table("catalog_service_specifications").Where("id = ? AND deleted_at IS NULL", newer).Count(&n).Error)
	assert.EqualValues(t, 1, n, "a newer stored version is not tombstoned by an older stamp")

	unknown := "RSU_" + uuid.NewString()
	require.NoError(t, store.TombstoneAbsentSpecification(ctx, unknown, c0))
	assert.Equal(t, "resync", source(unknown))

	require.NoError(t, store.TombstoneAbsentSpecification(ctx, newer, c0.Add(time.Hour)))
	assert.Equal(t, "resync", source(newer), "a live row at the stamp is tombstoned")
	require.NoError(t, store.RemoveSpecification(ctx, newer, c0.Add(2*time.Hour)))
	assert.Equal(t, "event", source(newer), "a delete event takes a resync tombstone over")
}

func TestCatalogStore_ReadyOnceMarkedLoaded(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec("DELETE FROM catalog_replica_state").Error)
	store := repository.NewCatalogStore(db)
	ctx := context.Background()

	c, err := store.LoadCatalog(ctx)
	require.NoError(t, err)
	assert.False(t, c.Ready)

	require.NoError(t, store.MarkCatalogLoaded(ctx, c0))
	require.NoError(t, store.MarkCatalogLoaded(ctx, c0.Add(time.Hour)), "marking twice keeps the first mark")
	c, err = store.LoadCatalog(ctx)
	require.NoError(t, err)
	assert.True(t, c.Ready)
	var at time.Time
	require.NoError(t, db.Raw("SELECT loaded_at FROM catalog_replica_state").Scan(&at).Error)
	assert.True(t, at.Equal(c0))
}

func TestCatalogStore_WritesAreAuditedAsTheActingUser(t *testing.T) {
	db := setupDB(t)
	store := repository.NewCatalogStore(db)
	id := "AUD_" + uuid.NewString()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|catalog")

	require.NoError(t, store.UpsertSpecification(ctx, spec(id, c0)))
	require.NoError(t, store.UpsertSpecification(context.Background(), spec(id+"x", c0)))

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'catalog_service_specifications'
		AND new_data->>'id' IN (?, ?) ORDER BY action_tstamp_clk`, id, id+"x").Scan(&users).Error)
	assert.Equal(t, []string{"auth0|catalog", audituser.SystemUser("order-decomposition")}, users)
}

func TestCatalogStore_ReportsStorageFailures(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		kind   string
		table  string
		call   func(domain.ServiceSpec, repoStore) error
		expect string
	}{
		{"upsert", "raw", "", func(s domain.ServiceSpec, st repoStore) error { return st.UpsertSpecification(ctx, s) }, "upsert catalog specification"},
		{"remove", "raw", "", func(s domain.ServiceSpec, st repoStore) error { return st.RemoveSpecification(ctx, s.ID, c0) }, "remove catalog specification"},
		{"tombstone", "raw", "", func(s domain.ServiceSpec, st repoStore) error { return st.TombstoneAbsentSpecification(ctx, s.ID, c0) }, "tombstone absent catalog specification"},
		{"mark", "raw", "", func(_ domain.ServiceSpec, st repoStore) error { return st.MarkCatalogLoaded(ctx, c0) }, "mark catalog loaded"},
		{"state", "query", "catalog_replica_state", func(_ domain.ServiceSpec, st repoStore) error { _, err := st.LoadCatalog(ctx); return err }, "load catalog state"},
		{"rows", "query", "catalog_service_specifications", func(_ domain.ServiceSpec, st repoStore) error { _, err := st.LoadCatalog(ctx); return err }, "load catalog failed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, tc.kind, tc.table)

			err := tc.call(spec("F_"+tc.name, c0), repository.NewCatalogStore(db))

			require.Error(t, err)
			assert.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), tc.expect)
		})
	}
}

type repoStore interface {
	UpsertSpecification(context.Context, domain.ServiceSpec) error
	TombstoneAbsentSpecification(context.Context, string, time.Time) error
	RemoveSpecification(context.Context, string, time.Time) error
	MarkCatalogLoaded(context.Context, time.Time) error
	LoadCatalog(context.Context) (domain.Catalog, error)
}
