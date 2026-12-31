package repository_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-inventory/internal/adapter/repository"
	"tmf/services/resource-inventory/internal/core/domain"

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

// newResource builds a resource of order orderID; name is unique per call so a test can filter on it.
func newResource(orderID, itemID, spec, state string, at time.Time) domain.Resource {
	r := domain.Resource{
		ID: uuid.NewString(), ResourceOrderID: orderID, ResourceOrderItemID: itemID, ExternalID: "so:" + itemID,
		PoolResourceID: uuid.NewString(), Name: "res-" + uuid.NewString(), SpecificationID: spec, State: state, CreatedAt: at,
	}
	if state == domain.StateRetired {
		end := at.Add(time.Hour)
		r.RetiredAt = &end
	}
	return r
}

func TestCreateResources_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	r := newResource(uuid.NewString(), "1", "RS_PORT", domain.StateReserved, t0)
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{r}))

	got, err := repo.GetResource(context.Background(), r.ID)
	require.NoError(t, err)
	assert.Equal(t, r, got)

	retired := newResource(uuid.NewString(), "1", "RS_PORT", domain.StateRetired, t0)
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{retired}))
	got, err = repo.GetResource(context.Background(), retired.ID)
	require.NoError(t, err)
	assert.Equal(t, retired, got)
	assert.Equal(t, time.UTC, got.RetiredAt.Location())
}

func TestCreateResources_NothingToStore(t *testing.T) {
	assert.NoError(t, repository.NewRepository(setupDB(t)).CreateResources(context.Background(), nil))
}

func idsOf(rs []domain.Resource) []string {
	ids := make([]string, len(rs))
	for i, r := range rs {
		ids[i] = r.ID
	}
	return ids
}

// A redelivered event builds new resource ids for the same resource order items: nothing may be
// stored twice, and another order's item with the same id is a different resource.
func TestCreateResources_IsIdempotentPerResourceOrderItem(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	orderID, spec := uuid.NewString(), "RS_IDEM_"+uuid.NewString()
	first := []domain.Resource{newResource(orderID, "1", spec, "reserved", t0), newResource(orderID, "2", spec, "reserved", t0)}
	again := []domain.Resource{newResource(orderID, "1", spec, "reserved", t0), newResource(orderID, "2", spec, "reserved", t0)}
	otherOrder := newResource(uuid.NewString(), "1", spec, "reserved", t0)

	require.NoError(t, repo.CreateResources(context.Background(), first))
	require.NoError(t, repo.CreateResources(context.Background(), again))
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{otherOrder}))

	got, total, err := repo.ListResources(context.Background(), domain.Filter{SpecificationID: spec}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	assert.ElementsMatch(t, []string{first[0].ID, first[1].ID, otherOrder.ID}, idsOf(got), "the first delivery's resources are kept")
}

func TestReleaseResources_RetiresTheOrdersResourcesOnly(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	orderID, spec := uuid.NewString(), "RS_REL_"+uuid.NewString()
	mine := []domain.Resource{newResource(orderID, "1", spec, "reserved", t0), newResource(orderID, "2", spec, "installed", t0)}
	other := newResource(uuid.NewString(), "1", spec, "reserved", t0)
	require.NoError(t, repo.CreateResources(context.Background(), append(mine, other)))
	at := t0.Add(2 * time.Hour)

	retiredEvent := []domain.Resource{newResource(orderID, "1", spec, "retired", at), newResource(orderID, "2", spec, "retired", at)}
	require.NoError(t, repo.ReleaseResources(context.Background(), orderID, retiredEvent, at))

	for _, r := range mine {
		got, err := repo.GetResource(context.Background(), r.ID)
		require.NoError(t, err)
		assert.Equal(t, "retired", got.State)
		require.NotNil(t, got.RetiredAt)
		assert.True(t, got.RetiredAt.Equal(at), "retired at the release time, got %s", got.RetiredAt)
		assert.Equal(t, r.ID, got.ID, "the existing record is retired, not replaced")
	}
	got, err := repo.GetResource(context.Background(), other.ID)
	require.NoError(t, err)
	assert.Equal(t, "reserved", got.State, "another order's resource is untouched")
	assert.Nil(t, got.RetiredAt)
	_, total, err := repo.ListResources(context.Background(), domain.Filter{SpecificationID: spec}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total, "the event's own resources did not duplicate the stored ones")
}

// The delete action releases one item of an order: only that item's resource is retired, the
// order's other resources stay as they are.
func TestReleaseResources_OfOneItemRetiresThatItemOnly(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	orderID, spec := uuid.NewString(), "RS_PART_"+uuid.NewString()
	mine := []domain.Resource{newResource(orderID, "1", spec, "reserved", t0), newResource(orderID, "2", spec, "reserved", t0)}
	require.NoError(t, repo.CreateResources(context.Background(), mine))
	at := t0.Add(time.Hour)

	require.NoError(t, repo.ReleaseResources(context.Background(), orderID, []domain.Resource{newResource(orderID, "2", spec, "retired", at)}, at))

	first, err := repo.GetResource(context.Background(), mine[0].ID)
	require.NoError(t, err)
	assert.Equal(t, "reserved", first.State, "an item that was not released keeps its resource")
	second, err := repo.GetResource(context.Background(), mine[1].ID)
	require.NoError(t, err)
	assert.Equal(t, "retired", second.State)
}

func TestReleaseResources_IsIdempotent(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	orderID, spec := uuid.NewString(), "RS_REL2_"+uuid.NewString()
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{newResource(orderID, "1", spec, "reserved", t0)}))
	first, later := t0.Add(time.Hour), t0.Add(5*time.Hour)

	require.NoError(t, repo.ReleaseResources(context.Background(), orderID, []domain.Resource{newResource(orderID, "1", spec, "retired", first)}, first))
	require.NoError(t, repo.ReleaseResources(context.Background(), orderID, []domain.Resource{newResource(orderID, "1", spec, "retired", later)}, later))

	got, total, err := repo.ListResources(context.Background(), domain.Filter{SpecificationID: spec}, 0, 10)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	assert.True(t, got[0].RetiredAt.Equal(first), "the first retirement time is kept, got %s", got[0].RetiredAt)
}

// A cancellation that overtakes its completion stores the resources retired; the late completion
// conflicts on the unique key and must not bring them back.
func TestReleaseResources_BeforeTheCompletionIsNotRevived(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	orderID, spec := uuid.NewString(), "RS_ORD_"+uuid.NewString()
	at := t0.Add(time.Hour)

	require.NoError(t, repo.ReleaseResources(context.Background(), orderID, []domain.Resource{newResource(orderID, "1", spec, "retired", at)}, at))
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{newResource(orderID, "1", spec, "reserved", t0)}))

	got, total, err := repo.ListResources(context.Background(), domain.Filter{SpecificationID: spec}, 0, 10)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	assert.Equal(t, "retired", got[0].State)
}

func TestReleaseResources_NothingStoredForAnOrderWithoutItems(t *testing.T) {
	assert.NoError(t, repository.NewRepository(setupDB(t)).ReleaseResources(context.Background(), uuid.NewString(), nil, t0))
}

func TestWrites_AuditTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	orderID, spec := uuid.NewString(), "RS_AUD_"+uuid.NewString()
	r := newResource(orderID, "1", spec, "reserved", t0)

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repo.CreateResources(ctx, []domain.Resource{r}))
	r2 := newResource(uuid.NewString(), "1", spec, "reserved", t0)
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{r2}))
	require.NoError(t, repo.ReleaseResources(ctx, orderID, nil, t0.Add(time.Hour)))

	var users []string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ? ORDER BY action_tstamp_clk", r.ID).Scan(&users).Error)
	assert.Equal(t, []string{"alice", "alice"}, users, "the insert and the retirement are attributed")
	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", r2.ID).Scan(&user).Error)
	assert.Equal(t, "system.resource-inventory", user)
}

func TestWriteFailures(t *testing.T) {
	r := func() []domain.Resource {
		return []domain.Resource{newResource(uuid.NewString(), "1", "RS_PORT", "reserved", t0)}
	}
	t.Run("create: set_config", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		err := repository.NewRepository(db).CreateResources(context.Background(), r())
		assert.ErrorIs(t, err, errInjected)
		assert.Contains(t, err.Error(), "db create resources failed")
	})
	t.Run("create: insert", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "resources")
		assert.ErrorIs(t, repository.NewRepository(db).CreateResources(context.Background(), r()), errInjected)
	})
	t.Run("release: set_config", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		err := repository.NewRepository(db).ReleaseResources(context.Background(), uuid.NewString(), r(), t0)
		assert.ErrorIs(t, err, errInjected)
		assert.Contains(t, err.Error(), "db release resources failed")
	})
	t.Run("release: insert", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "resources")
		assert.ErrorIs(t, repository.NewRepository(db).ReleaseResources(context.Background(), uuid.NewString(), r(), t0), errInjected)
	})
	t.Run("release: update", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "resources")
		assert.ErrorIs(t, repository.NewRepository(db).ReleaseResources(context.Background(), uuid.NewString(), nil, t0), errInjected)
	})
}

func TestGetResource(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	_, err := repo.GetResource(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	db := setupDB(t)
	failWhen(t, db, "query", "resources")
	_, err = repository.NewRepository(db).GetResource(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestListResources_FiltersPagesAndOrders(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	spec, otherSpec := "RS_LIST_"+uuid.NewString(), "RS_OTHER_"+uuid.NewString()
	orderID := uuid.NewString()
	oldest := newResource(orderID, "1", spec, "reserved", t0)
	middle := newResource(orderID, "2", spec, "retired", t0.Add(time.Minute))
	newest := newResource(orderID, "3", spec, "reserved", t0.Add(2*time.Minute))
	elsewhere := newResource(uuid.NewString(), "1", otherSpec, "reserved", t0.Add(3*time.Minute))
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{oldest, middle, newest, elsewhere}))
	list := func(f domain.Filter, offset, limit int) ([]string, int) {
		got, total, err := repo.ListResources(context.Background(), f, offset, limit)
		require.NoError(t, err)
		return idsOf(got), total
	}

	ids, total := list(domain.Filter{SpecificationID: spec}, 0, 10)
	assert.Equal(t, []string{newest.ID, middle.ID, oldest.ID}, ids, "newest first")
	assert.Equal(t, 3, total)

	ids, total = list(domain.Filter{SpecificationID: spec}, 1, 1)
	assert.Equal(t, []string{middle.ID}, ids)
	assert.Equal(t, 3, total, "the total ignores paging")

	ids, total = list(domain.Filter{SpecificationID: spec, State: "reserved"}, 0, 10)
	assert.Equal(t, []string{newest.ID, oldest.ID}, ids)
	assert.Equal(t, 2, total)

	ids, _ = list(domain.Filter{Name: middle.Name}, 0, 10)
	assert.Equal(t, []string{middle.ID}, ids)

	ids, _ = list(domain.Filter{ExternalID: "so:3", SpecificationID: spec}, 0, 10)
	assert.Equal(t, []string{newest.ID}, ids)

	ids, total = list(domain.Filter{SpecificationID: spec, State: "inService"}, 0, 10)
	assert.Empty(t, ids)
	assert.Zero(t, total)

	ids, total = list(domain.Filter{SpecificationID: otherSpec, Name: oldest.Name}, 0, 10)
	assert.Empty(t, ids, "the filters combine (and)")
	assert.Zero(t, total)
}

func TestListResources_Failures(t *testing.T) {
	t.Run("count", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "resources")
		_, _, err := repository.NewRepository(db).ListResources(context.Background(), domain.Filter{}, 0, 10)
		assert.ErrorIs(t, err, errInjected)
		assert.Contains(t, err.Error(), "count")
	})
	t.Run("page", func(t *testing.T) {
		db := setupDB(t)
		// The count has no LIMIT clause; only the page query does.
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail:page", func(tx *gorm.DB) {
			if _, ok := tx.Statement.Clauses["LIMIT"]; ok {
				_ = tx.AddError(errInjected)
			}
		}))
		_, _, err := repository.NewRepository(db).ListResources(context.Background(), domain.Filter{}, 0, 10)
		assert.ErrorIs(t, err, errInjected)
		assert.Contains(t, err.Error(), "db list resources failed")
	})
}

// stateOf reads the state of the resource.
func stateOf(t *testing.T, repo interface {
	GetResource(context.Context, string) (domain.Resource, error)
}, r domain.Resource) string {
	t.Helper()
	got, err := repo.GetResource(context.Background(), r.ID)
	require.NoError(t, err)
	return got.State
}

// withExternalID builds a resource of the order whose externalId is ext (the join key of the
// activation event).
func withExternalID(r domain.Resource, ext string) domain.Resource {
	r.ExternalID = ext
	return r
}

func TestActivateResources_MovesTheActivatedServicesResourcesInService(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ext := "so-" + uuid.NewString() + ":1"
	orderID, other, spec := uuid.NewString(), uuid.NewString(), "RS_ACT_"+uuid.NewString()
	reserved := withExternalID(newResource(orderID, "1", spec, "reserved", t0), ext)
	installed := withExternalID(newResource(orderID, "2", spec, "installed", t0), ext)
	retired := withExternalID(newResource(orderID, "3", spec, "retired", t0), ext)
	otherItem := withExternalID(newResource(other, "1", spec, "reserved", t0), "so-"+uuid.NewString()+":2")
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{reserved, installed, retired, otherItem}))

	require.NoError(t, repo.ActivateResources(context.Background(), ext, t0.Add(time.Hour)))

	assert.Equal(t, "inService", stateOf(t, repo, reserved))
	assert.Equal(t, "inService", stateOf(t, repo, installed))
	assert.Equal(t, "retired", stateOf(t, repo, retired), "a retired resource is never revived")
	assert.Equal(t, "reserved", stateOf(t, repo, otherItem), "another service's resource is untouched")
	got, err := repo.GetResource(context.Background(), retired.ID)
	require.NoError(t, err)
	assert.NotNil(t, got.RetiredAt)
}

func TestActivateResources_IsIdempotent(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ext := "so-" + uuid.NewString() + ":1"
	r := withExternalID(newResource(uuid.NewString(), "1", "RS_ACT2_"+uuid.NewString(), "reserved", t0), ext)
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{r}))

	require.NoError(t, repo.ActivateResources(context.Background(), ext, t0.Add(time.Hour)))
	var firstUpdate time.Time
	require.NoError(t, db.Raw("SELECT updated_at FROM resources WHERE id = ?", r.ID).Scan(&firstUpdate).Error)
	require.NoError(t, repo.ActivateResources(context.Background(), ext, t0.Add(5*time.Hour)))

	assert.Equal(t, "inService", stateOf(t, repo, r))
	var updated time.Time
	require.NoError(t, db.Raw("SELECT updated_at FROM resources WHERE id = ?", r.ID).Scan(&updated).Error)
	assert.True(t, updated.Equal(firstUpdate), "the redelivery changed nothing")
	var marks int
	require.NoError(t, db.Raw("SELECT count(*) FROM service_activations WHERE external_id = ?", ext).Scan(&marks).Error)
	assert.Equal(t, 1, marks, "one marker per activation")
}

// The activation can be seen before the completion of the resource order (two queues): the late
// completion must record the resources already in service, and a retirement that came first stays.
func TestActivateResources_BeforeTheCompletionIsApplied(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ext := "so-" + uuid.NewString() + ":1"
	orderID, spec := uuid.NewString(), "RS_ACT3_"+uuid.NewString()
	require.NoError(t, repo.ActivateResources(context.Background(), ext, t0))

	late := withExternalID(newResource(orderID, "1", spec, "reserved", t0), ext)
	otherService := withExternalID(newResource(orderID, "2", spec, "reserved", t0), "so-"+uuid.NewString()+":9")
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{late, otherService}))

	assert.Equal(t, "inService", stateOf(t, repo, late))
	assert.Equal(t, "reserved", stateOf(t, repo, otherService))
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{withExternalID(newResource(orderID, "1", spec, "reserved", t0), ext)}))
	assert.Equal(t, "inService", stateOf(t, repo, late), "a redelivered completion keeps the state")
}

func TestActivateResources_ARetirementThatCameFirstIsNotRevived(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	ext := "so-" + uuid.NewString() + ":1"
	orderID, spec := uuid.NewString(), "RS_ACT4_"+uuid.NewString()
	at := t0.Add(time.Hour)
	gone := withExternalID(newResource(orderID, "1", spec, "retired", at), ext)
	require.NoError(t, repo.ReleaseResources(context.Background(), orderID, []domain.Resource{gone}, at))

	require.NoError(t, repo.ActivateResources(context.Background(), ext, at))
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{withExternalID(newResource(orderID, "1", spec, "reserved", t0), ext)}))

	assert.Equal(t, "retired", stateOf(t, repo, gone))
}

func TestActivateResources_AuditsTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ext := "so-" + uuid.NewString() + ":1"
	r := withExternalID(newResource(uuid.NewString(), "1", "RS_ACT5_"+uuid.NewString(), "reserved", t0), ext)
	require.NoError(t, repo.CreateResources(context.Background(), []domain.Resource{r}))

	require.NoError(t, repo.ActivateResources(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob"), ext, t0))

	var users []string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE table_name = 'resources' AND action = 'U' AND new_data->>'id' = ?", r.ID).Scan(&users).Error)
	assert.Equal(t, []string{"bob"}, users)
	var markers []string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE table_name = 'service_activations' AND new_data->>'external_id' = ?", ext).Scan(&markers).Error)
	assert.Equal(t, []string{"bob"}, markers)
}

func TestActivateResources_Failures(t *testing.T) {
	t.Run("set_config", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		err := repository.NewRepository(db).ActivateResources(context.Background(), "so:1", t0)
		assert.ErrorIs(t, err, errInjected)
		assert.Contains(t, err.Error(), "db activate resources failed")
	})
	t.Run("marker insert", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "service_activations")
		assert.ErrorIs(t, repository.NewRepository(db).ActivateResources(context.Background(), "so:1", t0), errInjected)
	})
	t.Run("lock", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "pg_advisory_xact_lock")
		assert.ErrorIs(t, repository.NewRepository(db).ActivateResources(context.Background(), "so:1", t0), errInjected)
	})
	t.Run("update", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "resources")
		assert.ErrorIs(t, repository.NewRepository(db).ActivateResources(context.Background(), "so:1", t0), errInjected)
	})
	t.Run("create: lock", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "pg_advisory_xact_lock")
		r := withExternalID(newResource(uuid.NewString(), "1", "RS_PORT", "reserved", t0), "so:1")
		assert.ErrorIs(t, repository.NewRepository(db).CreateResources(context.Background(), []domain.Resource{r}), errInjected)
	})
	t.Run("create applies the marker", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "update", "resources")
		r := withExternalID(newResource(uuid.NewString(), "1", "RS_PORT", "reserved", t0), "so:1")
		assert.ErrorIs(t, repository.NewRepository(db).CreateResources(context.Background(), []domain.Resource{r}), errInjected)
	})
}

// rendezvous makes two transactions meet right after a write: each waits, with its write
// uncommitted, until the other has also written. That is the interleaving of the lost update, where
// both then act blind to the other's write. With the lock the second transaction cannot reach its
// write until the first commits, so the first stops waiting when a pg_locks probe shows another
// backend blocked on a lock (bounded by rendezvousTimeout, so a missing probe hit cannot hang).
type rendezvous struct {
	mu      sync.Mutex
	arrived int
	both    chan struct{}
	probe   *gorm.DB
}

const rendezvousTimeout = 15 * time.Second

func newRendezvous(probe *gorm.DB) *rendezvous {
	return &rendezvous{both: make(chan struct{}), probe: probe}
}

// waitingLockTypes returns the lock type of every backend of the probe's database that is blocked
// on a lock (of the given type, or any when empty). It is limited to the current database: the
// server hosts the databases of other tests, and a lock wait there must not end the rendezvous.
func (r *rendezvous) waitingLockTypes(locktype string) []string {
	var types []string
	// pg_locks.database is null for transaction id locks, so the database is taken from the backend.
	err := r.probe.Raw(`SELECT l.locktype FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE NOT l.granted AND ($1 = '' OR l.locktype = $1) AND a.datname = current_database()`, locktype).Scan(&types).Error
	if err != nil {
		return nil
	}
	return types
}

// lockWaiting reports whether some backend of the database is blocked on an advisory lock.
func (r *rendezvous) lockWaiting() bool { return len(r.waitingLockTypes("advisory")) > 0 }

func (r *rendezvous) meet() {
	r.mu.Lock()
	r.arrived++
	if r.arrived == 2 {
		close(r.both)
	}
	r.mu.Unlock()
	deadline := time.After(rendezvousTimeout)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-r.both:
			return
		case <-deadline:
			return
		case <-tick.C:
			if r.lockWaiting() {
				return
			}
		}
	}
}

// meetAfter makes the first statement of the given kind ("create" or "update") on table on db meet
// the other transaction at r.
func meetAfter(t *testing.T, db *gorm.DB, kind, table string, r *rendezvous) {
	t.Helper()
	var once sync.Once
	fn := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			once.Do(r.meet)
		}
	}
	var err error
	if kind == "create" {
		err = db.Callback().Create().After("gorm:create").Register("meet:"+kind+table, fn)
	} else {
		err = db.Callback().Update().After("gorm:update").Register("meet:"+kind+table, fn)
	}
	require.NoError(t, err)
}

// meetAfterInsert makes the first insert into table on db meet the other transaction at r.
func meetAfterInsert(t *testing.T, db *gorm.DB, table string, r *rendezvous) {
	t.Helper()
	meetAfter(t, db, "create", table, r)
}

// interleave runs a and b concurrently and requires both to succeed.
func interleave(t *testing.T, a, b func() error) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, fn := range []func() error{a, b} {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = fn() }()
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
}

// The activation (marker insert, then resource update) and the completion (resource insert, then
// update where a marker exists) both miss each other's uncommitted insert under READ COMMITTED; the
// advisory lock must make one wait for the other so the resources end in service.
func TestActivateAndCreate_InterleavedNeverLeaveResourcesReserved(t *testing.T) {
	ctx := context.Background()
	ext := "so-" + uuid.NewString() + ":1"
	res := withExternalID(newResource(uuid.NewString(), "1", "RS_RACE_"+uuid.NewString(), "reserved", t0), ext)
	activateDB, createDB := setupDB(t), setupDB(t)
	r := newRendezvous(setupDB(t))
	meetAfterInsert(t, activateDB, "service_activations", r)
	meetAfterInsert(t, createDB, "resources", r)

	interleave(t,
		func() error { return repository.NewRepository(activateDB).ActivateResources(ctx, ext, t0) },
		func() error { return repository.NewRepository(createDB).CreateResources(ctx, []domain.Resource{res}) })

	assert.Equal(t, "inService", stateOf(t, repository.NewRepository(setupDB(t)), res))
}

func TestCreateResources_LocksSeveralExternalIDsWithoutDeadlock(t *testing.T) {
	ctx := context.Background()
	repo := repository.NewRepository(setupDB(t))
	orderA, orderB, spec := uuid.NewString(), uuid.NewString(), "RS_LOCK_"+uuid.NewString()
	a1, a2 := withExternalID(newResource(orderA, "1", spec, "reserved", t0), "so-z:1"), withExternalID(newResource(orderA, "2", spec, "reserved", t0), "so-a:1")
	a3 := withExternalID(newResource(orderA, "3", spec, "reserved", t0), "so-z:1")
	b1, b2 := withExternalID(newResource(orderB, "1", spec, "reserved", t0), "so-a:1"), withExternalID(newResource(orderB, "2", spec, "reserved", t0), "so-z:1")
	interleave(t,
		func() error { return repo.CreateResources(ctx, []domain.Resource{a1, a2, a3}) },
		func() error { return repo.CreateResources(ctx, []domain.Resource{b1, b2}) })
}

// meetAfterFirstActivationLock makes the first activation advisory lock taken through db meet the
// other transaction at r, each holding that lock. The order lock shares the statement text but not
// its namespace argument, so it is told apart by the bound namespace. The returned counter reports
// how many times the pause fired, so a test can fail loudly when the match never triggers.
func meetAfterFirstActivationLock(t *testing.T, db *gorm.DB, r *rendezvous) *atomic.Int32 {
	t.Helper()
	var once sync.Once
	fired := new(atomic.Int32)
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("meet:activation-lock", func(tx *gorm.DB) {
		if !strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") {
			return
		}
		for _, v := range tx.Statement.Vars {
			if v == "resource-inventory.activation" {
				once.Do(func() { fired.Add(1); r.meet() })
				return
			}
		}
	}))
	return fired
}

// Two completions lock overlapping external-id sets given in opposite orders. Each holds its first
// activation lock until the other holds its own (or is blocked on it), so without the sort in
// lockActivations each then waits for the lock the other holds and Postgres aborts one with a
// deadlock. Sorted, both start at the same id: the second blocks there, the first goes on and
// commits, and neither fails.
func TestCreateResources_OppositeLockOrdersDoNotDeadlock(t *testing.T) {
	ctx := context.Background()
	spec := "RS_SORT_" + uuid.NewString()
	lo, hi := "so-a-"+uuid.NewString()+":1", "so-b-"+uuid.NewString()+":1"
	orderA, orderB := uuid.NewString(), uuid.NewString()
	a := []domain.Resource{
		withExternalID(newResource(orderA, "1", spec, "reserved", t0), hi),
		withExternalID(newResource(orderA, "2", spec, "reserved", t0), lo),
	}
	b := []domain.Resource{
		withExternalID(newResource(orderB, "1", spec, "reserved", t0), lo),
		withExternalID(newResource(orderB, "2", spec, "reserved", t0), hi),
	}
	dbA, dbB := setupDB(t), setupDB(t)
	r := newRendezvous(setupDB(t))
	firedA := meetAfterFirstActivationLock(t, dbA, r)
	firedB := meetAfterFirstActivationLock(t, dbB, r)

	interleave(t,
		func() error { return repository.NewRepository(dbA).CreateResources(ctx, a) },
		func() error { return repository.NewRepository(dbB).CreateResources(ctx, b) })

	require.EqualValues(t, 1, firedA.Load(), "activation-lock pause never fired on handle A: the statement or namespace match is stale")
	require.EqualValues(t, 1, firedB.Load(), "activation-lock pause never fired on handle B: the statement or namespace match is stale")
	check := repository.NewRepository(setupDB(t))
	for _, res := range append(a, b...) {
		assert.Equal(t, "reserved", stateOf(t, check, res))
	}
}

// waitUntil polls cond every 10 ms until it holds or rendezvousTimeout passes.
func waitUntil(cond func() bool) {
	deadline := time.Now().Add(rendezvousTimeout)
	for time.Now().Before(deadline) && !cond() {
		time.Sleep(10 * time.Millisecond)
	}
}

// A cancellation that carries no items inserts nothing, so no unique-index conflict serialises it
// with a racing completion of the same order. The cancellation is started while the completion has
// inserted but not committed: without the order lock it retires nothing (the uncommitted rows are
// invisible) and finishes, and the completion then commits reserved resources nobody retires. With
// the lock it waits for the commit (seen through pg_locks) and then retires them.
func TestReleaseWithoutItems_RacingCreateLeavesNothingReserved(t *testing.T) {
	ctx := context.Background()
	orderID := uuid.NewString()
	res := newResource(orderID, "1", "RS_CANCEL_"+uuid.NewString(), "reserved", t0)
	releaseDB, createDB := setupDB(t), setupDB(t)
	probe := newRendezvous(setupDB(t))
	inserted, released := make(chan struct{}), make(chan struct{})
	var once sync.Once
	require.NoError(t, createDB.Callback().Create().After("gorm:create").Register("hold:resources", func(tx *gorm.DB) {
		if tx.Statement.Table != "resources" {
			return
		}
		once.Do(func() {
			close(inserted)
			// Hold the uncommitted insert until the cancellation is blocked or has finished.
			waitUntil(func() bool {
				select {
				case <-released:
					return true
				default:
					return probe.lockWaiting()
				}
			})
		})
	}))

	interleave(t,
		func() error {
			<-inserted
			defer close(released)
			return repository.NewRepository(releaseDB).ReleaseResources(ctx, orderID, nil, t0.Add(time.Hour))
		},
		func() error { return repository.NewRepository(createDB).CreateResources(ctx, []domain.Resource{res}) })

	assert.Equal(t, "retired", stateOf(t, repository.NewRepository(setupDB(t)), res))
}

// recordInsertOrder returns a getter of the resource_order_item_id sequence of every row inserted
// through db into resources, in statement order.
func recordInsertOrder(t *testing.T, db *gorm.DB) func() []string {
	t.Helper()
	var mu sync.Mutex
	var items []string
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("record:items", func(tx *gorm.DB) {
		rows, ok := tx.Statement.Dest.(*[]repository.ResourceTable)
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, row := range *rows {
			items = append(items, row.ResourceOrderItemID)
		}
	}))
	return func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), items...) }
}

func TestInserts_AreInDeterministicItemOrder(t *testing.T) {
	ctx := context.Background()
	spec := "RS_ORDER_" + uuid.NewString()
	build := func(orderID string) []domain.Resource {
		return []domain.Resource{
			newResource(orderID, "3", spec, "reserved", t0),
			newResource(orderID, "1", spec, "reserved", t0),
			newResource(orderID, "2", spec, "reserved", t0),
		}
	}
	t.Run("create", func(t *testing.T) {
		db := setupDB(t)
		got := recordInsertOrder(t, db)
		in := build(uuid.NewString())
		require.NoError(t, repository.NewRepository(db).CreateResources(ctx, in))
		assert.Equal(t, []string{"1", "2", "3"}, got())
		assert.Equal(t, []string{"3", "1", "2"}, []string{in[0].ResourceOrderItemID, in[1].ResourceOrderItemID, in[2].ResourceOrderItemID}, "the caller's slice is not reordered")
	})
	t.Run("release", func(t *testing.T) {
		db := setupDB(t)
		got := recordInsertOrder(t, db)
		orderID := uuid.NewString()
		require.NoError(t, repository.NewRepository(db).ReleaseResources(ctx, orderID, build(orderID), t0))
		assert.Equal(t, []string{"1", "2", "3"}, got())
	})
}

func TestOrderLock_FailureIsReported(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "raw", "pg_advisory_xact_lock")
	err := repository.NewRepository(db).ReleaseResources(context.Background(), uuid.NewString(), nil, t0)
	assert.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "db release resources failed")
}

// The order lock is taken first, so a failure of the activation locks that follow is a separate path.
func TestCreateResources_ActivationLockFailureAfterTheOrderLock(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail:activation-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") && len(tx.Statement.Vars) > 0 && tx.Statement.Vars[0] == "resource-inventory.activation" {
			_ = tx.AddError(errInjected)
		}
	}))
	r := newResource(uuid.NewString(), "1", "RS_PORT", "reserved", t0)
	assert.ErrorIs(t, repository.NewRepository(db).CreateResources(context.Background(), []domain.Resource{r}), errInjected)
}

// otherDatabase creates a database next to the test one on the same server and returns a handle to
// it; both are removed with the test.
func otherDatabase(t *testing.T, admin *gorm.DB) *gorm.DB {
	t.Helper()
	name := "probe_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	u, err := url.Parse(strings.TrimSpace(dbURL))
	require.NoError(t, err)
	u.Path = "/" + name
	db, err := gorm.Open(gormPostgres.Open(u.String()), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// blockOnAdvisoryLock makes one transaction on db hold an advisory lock and another wait for it, and
// returns once the waiter is blocked (seen through db itself). The returned func releases both.
func blockOnAdvisoryLock(t *testing.T, db *gorm.DB) func() {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT pg_advisory_xact_lock(42, 42)").Error; err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	go func() {
		defer wg.Done()
		_ = db.Exec("SELECT pg_advisory_xact_lock(42, 42)").Error
	}()
	probe := newRendezvous(db)
	waitUntil(probe.lockWaiting)
	require.True(t, probe.lockWaiting(), "the second transaction should be blocked")
	return func() { close(release); wg.Wait() }
}

// The rendezvous probe must only see lock waits of its own database: a blocked advisory lock in
// another database of the server (another test's) must not end the wait early, while one in the
// probe's own database must.
func TestRendezvousProbe_IsScopedToItsDatabase(t *testing.T) {
	probe := newRendezvous(setupDB(t))
	assert.False(t, probe.lockWaiting())

	other := otherDatabase(t, setupDB(t))
	releaseOther := blockOnAdvisoryLock(t, other)
	assert.False(t, probe.lockWaiting(), "a lock wait in another database is not seen")
	releaseOther()

	releaseOwn := blockOnAdvisoryLock(t, setupDB(t))
	assert.True(t, probe.lockWaiting(), "a lock wait in the probe's own database is seen")
	releaseOwn()
}

// ReleaseResources updates every row of an order to retire; ActivateResources updates the rows of
// one external id. With no common lock the two queue on each other's row locks, taken in no defined
// order, which can deadlock. The release holds its updated rows uncommitted until the activation is
// blocked, and the lock the activation then waits on must be the advisory activation lock the
// release took before updating, not a lock on the release's rows (a transactionid lock).
func TestReleaseAndActivate_QueueOnTheActivationLockNotOnRows(t *testing.T) {
	ctx := context.Background()
	orderID, ext := uuid.NewString(), "so-"+uuid.NewString()+":1"
	res := withExternalID(newResource(orderID, "1", "RS_RELACT_"+uuid.NewString(), "reserved", t0), ext)
	require.NoError(t, repository.NewRepository(setupDB(t)).CreateResources(ctx, []domain.Resource{res}))

	releaseDB, activateDB := setupDB(t), setupDB(t)
	probe := newRendezvous(setupDB(t))
	updated := make(chan struct{})
	var once sync.Once
	var waiting []string
	require.NoError(t, releaseDB.Callback().Update().After("gorm:update").Register("hold:release", func(tx *gorm.DB) {
		if tx.Statement.Table != "resources" {
			return
		}
		once.Do(func() {
			close(updated)
			waitUntil(func() bool { waiting = probe.waitingLockTypes(""); return len(waiting) > 0 })
		})
	}))

	interleave(t,
		func() error {
			return repository.NewRepository(releaseDB).ReleaseResources(ctx, orderID, nil, t0.Add(time.Hour))
		},
		func() error {
			<-updated
			return repository.NewRepository(activateDB).ActivateResources(ctx, ext, t0.Add(2*time.Hour))
		})

	assert.Equal(t, []string{"advisory"}, waiting)
	assert.Equal(t, "retired", stateOf(t, repository.NewRepository(setupDB(t)), res))
}

func TestReleaseResources_ActivationLockAndLookupFailures(t *testing.T) {
	t.Run("lookup", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "resources")
		assert.ErrorIs(t, repository.NewRepository(db).ReleaseResources(context.Background(), uuid.NewString(), nil, t0), errInjected)
	})
	t.Run("activation lock", func(t *testing.T) {
		db := setupDB(t)
		require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail:activation-lock", func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") && len(tx.Statement.Vars) > 0 && tx.Statement.Vars[0] == "resource-inventory.activation" {
				_ = tx.AddError(errInjected)
			}
		}))
		orderID := uuid.NewString()
		require.NoError(t, repository.NewRepository(setupDB(t)).CreateResources(context.Background(), []domain.Resource{newResource(orderID, "1", "RS_PORT", "reserved", t0)}))
		assert.ErrorIs(t, repository.NewRepository(db).ReleaseResources(context.Background(), orderID, nil, t0), errInjected)
	})
}
