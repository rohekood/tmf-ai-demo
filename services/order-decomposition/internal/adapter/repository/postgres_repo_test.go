package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/core/domain"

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
// the table. db comes from setupDB, so the callback only affects the calling test.
func failWhen(t *testing.T, db *gorm.DB, kind, table string) {
	t.Helper()
	fn := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(errInjected)
		}
	}
	var err error
	switch kind {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register("fail:create:"+table, fn)
	case "delete":
		err = db.Callback().Delete().Before("gorm:delete").Register("fail:delete:"+table, fn)
	case "query":
		err = db.Callback().Query().Before("gorm:query").Register("fail:query:"+table, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+table, func(tx *gorm.DB) { _ = tx.AddError(errInjected) })
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newDecomposition(orderID string) domain.Decomposition {
	so := domain.ServiceOrder{
		ExternalID: orderID, OrderID: orderID, SagaID: "saga", CustomerID: "cust",
		Items: []domain.ServiceOrderItem{{ID: "1.1", Action: "add", ProductOrderItemID: "1", OfferingID: "PO_FIBER_1G_BUNDLE"}},
	}
	return domain.Decomposition{
		ID: uuid.NewString(), OrderID: orderID, SagaID: "saga", CustomerID: "cust",
		ServiceOrder: so, UnmappedItems: []string{"2"}, CreatedAt: t0,
	}
}

func newEvent(orderID string) *domain.OutboxEvent {
	return &domain.OutboxEvent{
		ID: uuid.NewString(), Topic: domain.TopicServiceOrderCreate, Payload: []byte(`{"orderId":"` + orderID + `"}`),
		Status: domain.OutboxStatusPending, CreatedAt: t0,
	}
}

// eventOf is the builder of a fixed event.
func eventOf(evt *domain.OutboxEvent) func(domain.Decomposition) *domain.OutboxEvent {
	return func(domain.Decomposition) *domain.OutboxEvent { return evt }
}

func outboxRows(t *testing.T, db *gorm.DB, orderID string) []repository.OutboxTable {
	t.Helper()
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("payload->>'orderId' = ?", orderID).Find(&rows).Error)
	return rows
}

func TestSaveDecomposition_StoresTheDecompositionAndQueuesTheCommand(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	orderID := uuid.NewString()
	d := newDecomposition(orderID)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|u1")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")

	stored, err := repo.SaveDecomposition(ctx, d, eventOf(newEvent(orderID)))

	require.NoError(t, err)
	assert.True(t, stored)
	var row repository.DecompositionTable
	require.NoError(t, db.First(&row, "order_id = ?", orderID).Error)
	assert.Equal(t, d.ID, row.ID)
	assert.Equal(t, "saga", row.SagaID)
	assert.Equal(t, "cust", row.CustomerID)
	assert.JSONEq(t, `["2"]`, row.UnmappedItems)
	assert.Contains(t, row.ServiceOrder, `"serviceOrderItem"`)
	rows := outboxRows(t, db, orderID)
	require.Len(t, rows, 1)
	assert.Equal(t, domain.TopicServiceOrderCreate, rows[0].Topic)
	assert.Equal(t, domain.OutboxStatusPending, rows[0].Status)
	assert.JSONEq(t, `{"user":"auth0|u1","X-User-ID":"auth0|u1","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
}

func TestSaveDecomposition_RedeliveryStoresAndQueuesNothing(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	orderID := uuid.NewString()
	_, err := repo.SaveDecomposition(context.Background(), newDecomposition(orderID), eventOf(newEvent(orderID)))
	require.NoError(t, err)

	stored, err := repo.SaveDecomposition(context.Background(), newDecomposition(orderID), eventOf(newEvent(orderID)))

	require.NoError(t, err)
	assert.False(t, stored)
	var n int64
	require.NoError(t, db.Model(&repository.DecompositionTable{}).Where("order_id = ?", orderID).Count(&n).Error)
	assert.EqualValues(t, 1, n)
	rows := outboxRows(t, db, orderID)
	require.Len(t, rows, 1, "the redelivery queued no second command")
	assert.Nil(t, rows[0].Headers, "a message without identity stores no headers")
}

func TestSaveDecomposition_WithoutACommand(t *testing.T) {
	db := setupDB(t)
	orderID := uuid.NewString()

	stored, err := repository.NewRepository(db).SaveDecomposition(context.Background(), newDecomposition(orderID), eventOf(nil))

	require.NoError(t, err)
	assert.True(t, stored)
	assert.Empty(t, outboxRows(t, db, orderID))
}

func TestSaveDecomposition_LegacyUserKeyAndAuditUser(t *testing.T) {
	db := setupDB(t)
	orderID := uuid.NewString()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUser, "legacy-user")

	_, err := repository.NewRepository(db).SaveDecomposition(ctx, newDecomposition(orderID), eventOf(newEvent(orderID)))

	require.NoError(t, err)
	rows := outboxRows(t, db, orderID)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{"user":"legacy-user","X-User-ID":"legacy-user"}`, string(rows[0].Headers))
	var who string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'decompositions' AND new_data->>'order_id' = ?`, orderID).Scan(&who).Error)
	assert.Equal(t, audituser.FromContext(ctx, ""), who, "the audit trigger attributes the insert to the acting user")
}

func TestSaveDecomposition_Failures(t *testing.T) {
	for _, tc := range []struct{ name, kind, table string }{
		{"decomposition insert", "create", "decompositions"},
		{"outbox insert", "create", "outbox_events"},
		{"audit user", "raw", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, tc.kind, tc.table)
			orderID := uuid.NewString()

			stored, err := repository.NewRepository(db).SaveDecomposition(context.Background(), newDecomposition(orderID), eventOf(newEvent(orderID)))

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db save decomposition failed")
			assert.False(t, stored)
			var n int64
			require.NoError(t, setupDB(t).Model(&repository.DecompositionTable{}).Where("order_id = ?", orderID).Count(&n).Error)
			assert.Zero(t, n, "the transaction rolled back")
		})
	}
}

func TestOutboxStatusDefaultMatchesTheDomainConstant(t *testing.T) {
	db := setupDB(t)
	id := uuid.NewString()
	require.NoError(t, db.Exec("INSERT INTO outbox_events (id, topic, payload) VALUES (?, 't', '{}')", id).Error)
	var status string
	require.NoError(t, db.Raw("SELECT status FROM outbox_events WHERE id = ?", id).Scan(&status).Error)
	assert.Equal(t, domain.OutboxStatusPending, status)
}

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(status string, at time.Time) string {
		id := uuid.NewString()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: id, Topic: domain.TopicServiceOrderCreate, Payload: []byte(`{}`), Status: status, CreatedAt: at,
		}).Error)
		return id
	}
	oldPublished := mk(domain.OutboxStatusPublished, ancient)
	oldPending := mk(domain.OutboxStatusPending, ancient)
	freshPublished := mk(domain.OutboxStatusPublished, time.Now())

	removed, err := repo.PruneOutbox(context.Background(), ancient.AddDate(1, 0, 0))

	require.NoError(t, err)
	assert.GreaterOrEqual(t, removed, int64(1), "other tests' ancient published rows may go too")
	var left []string
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("id IN ?", []string{oldPublished, oldPending, freshPublished}).Pluck("id", &left).Error)
	assert.ElementsMatch(t, []string{oldPending, freshPublished}, left, "a PENDING row is never pruned, nor a recent published one")
}

func TestPruneOutbox_Failure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "delete", "outbox_events")
	removed, err := repository.NewRepository(db).PruneOutbox(context.Background(), time.Now())
	assert.ErrorIs(t, err, errInjected)
	assert.Zero(t, removed)
}

func TestPublishedOutboxPruning_HasAPartialIndexOnCreatedAt(t *testing.T) {
	db := setupDB(t)
	var def string
	require.NoError(t, db.Raw(`SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_outbox_published'`).Scan(&def).Error)
	assert.Contains(t, def, "(created_at)")
	assert.Contains(t, def, "WHERE ((status)::text = 'PUBLISHED'::text)")
}

// The migrations round-trip: down removes what up created, so a rollback leaves a clean database.
func TestMigrations_RoundTrip(t *testing.T) {
	_ = setupDB(t)
	admin := setupDB(t)
	name := "decomposition_migration_roundtrip"
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	url := strings.Replace(strings.TrimSpace(dbURL), "/backstage?", "/"+name+"?", 1)

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())
	require.NoError(t, m.Down())
	require.NoError(t, m.Up())
}

// Migration 5 (tombstone_source) applies to a populated table: existing rows, tombstones
// included, read as event tombstones, and rolling back keeps them.
func TestMigrations_TombstoneSourceOnAPopulatedTable(t *testing.T) {
	admin := setupDB(t)
	name := "decomposition_migration_populated"
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	url := strings.Replace(strings.TrimSpace(dbURL), "/backstage?", "/"+name+"?", 1)

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(4))
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Exec(`INSERT INTO catalog_service_specifications (id, spec_type, last_update, deleted_at)
		VALUES ('live', 'CFS', now(), NULL), ('dead', '', now(), now())`).Error)

	require.NoError(t, m.Up())
	var rows []struct{ ID, TombstoneSource string }
	require.NoError(t, db.Raw("SELECT id, tombstone_source FROM catalog_service_specifications ORDER BY id").Scan(&rows).Error)
	assert.Equal(t, "event", rows[0].TombstoneSource)
	assert.Equal(t, "event", rows[1].TombstoneSource)
	assert.Error(t, db.Exec("UPDATE catalog_service_specifications SET tombstone_source = 'other'").Error, "only event or resync")

	require.NoError(t, m.Migrate(4))
	var n int64
	require.NoError(t, db.Table("catalog_service_specifications").Count(&n).Error)
	assert.EqualValues(t, 2, n, "rolling back drops the column, not the rows")
}
