package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/repository"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"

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

func newOrder(sagaID string, at time.Time) domain.ProductOrder {
	return domain.NewOrder(domain.CreateCommand{
		SagaID: sagaID, CartID: "cart-1", CustomerID: "cust-1",
		Cart: []byte(`{"sagaId":"` + sagaID + `","items":[{"offeringId":"o1","quantity":2}]}`),
	}, at)
}

func eventFor(order domain.ProductOrder) domain.OutboxEvent {
	payload, _ := json.Marshal(map[string]string{"sagaId": order.SagaID, "orderId": order.ID})
	return domain.OutboxEvent{ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCreated, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: t0}
}

func TestCreateOrder_StoresTheOrderAndQueuesTheReplyInOneTransaction(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	ctx := context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|u1"), rabbitmq.ContextKeyCorrelationID, "corr-1")

	got, err := repo.CreateOrder(ctx, order, eventFor)

	require.NoError(t, err)
	assert.Equal(t, order.ID, got.ID)
	assert.Equal(t, order.SagaID, got.SagaID)
	assert.Equal(t, "cart-1", got.CartID)
	assert.Equal(t, "cust-1", got.CustomerID)
	assert.Equal(t, domain.StateAcknowledged, got.State)
	assert.JSONEq(t, string(order.Cart), string(got.Cart))

	var rows []repository.OutboxTable
	require.NoError(t, db.Where("payload->>'sagaId' = ?", order.SagaID).Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, rabbitmq.EvtOrderManagementCreated, rows[0].Topic)
	assert.Equal(t, domain.OutboxStatusPending, rows[0].Status)
	assert.JSONEq(t, `{"sagaId":"`+order.SagaID+`","orderId":"`+order.ID+`"}`, string(rows[0].Payload))
	assert.JSONEq(t, `{"user":"auth0|u1","X-User-ID":"auth0|u1","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))

	var auditUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND new_data->>'id' = ?`, order.ID).Scan(&auditUser).Error)
	assert.Equal(t, "auth0|u1", auditUser, "the order insert is audited as the commanding user")
}

func TestCreateOrder_ARedeliveryReturnsTheFirstOrderAndQueuesNoSecondPendingReply(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	sagaID := uuid.NewString()
	first, err := repo.CreateOrder(context.Background(), newOrder(sagaID, t0), eventFor)
	require.NoError(t, err)

	second, err := repo.CreateOrder(context.Background(), newOrder(sagaID, t0.Add(time.Hour)), eventFor)

	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID, "one order per saga")
	var orders int64
	require.NoError(t, db.Model(&repository.OrderTable{}).Where("saga_id = ?", sagaID).Count(&orders).Error)
	assert.EqualValues(t, 1, orders)
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("payload->>'sagaId' = ?", sagaID).Find(&rows).Error)
	require.Len(t, rows, 1, "the reply still waiting in the outbox covers the redelivery")
	assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"`+first.ID+`"}`, string(rows[0].Payload))
	assert.Nil(t, rows[0].Headers, "a message without identity stores no headers")
}

func TestCreateOrder_ARedeliveryAfterThePublishedReplyRepeatsIt(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	sagaID := uuid.NewString()
	first, err := repo.CreateOrder(context.Background(), newOrder(sagaID, t0), eventFor)
	require.NoError(t, err)
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("payload->>'sagaId' = ?", sagaID).Update("status", domain.OutboxStatusPublished).Error)

	_, err = repo.CreateOrder(context.Background(), newOrder(sagaID, t0.Add(time.Hour)), eventFor)

	require.NoError(t, err)
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("payload->>'sagaId' = ?", sagaID).Find(&rows).Error)
	require.Len(t, rows, 2, "a reply lost downstream is repeated once the earlier one was published")
	for _, r := range rows {
		assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"`+first.ID+`"}`, string(r.Payload))
	}
}

func TestCreateOrder_ConcurrentDeliveriesOfOneSagaQueueOneReply(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	sagaID := uuid.NewString()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.CreateOrder(context.Background(), newOrder(sagaID, t0), eventFor)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	var events int64
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("payload->>'sagaId' = ?", sagaID).Count(&events).Error)
	assert.EqualValues(t, 1, events)
}

func TestCreateOrder_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"order insert", "create", "product_orders"},
		{"order read back", "query", "product_orders"},
		{"pending reply check", "query", "outbox_events"},
		{"outbox insert", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, tc.kind, tc.needle)
			repo := repository.NewRepository(db)
			sagaID := uuid.NewString()

			_, err := repo.CreateOrder(context.Background(), newOrder(sagaID, t0), eventFor)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db create order failed")
			var orders, events int64
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			require.NoError(t, clean.Model(&repository.OrderTable{}).Where("saga_id = ?", sagaID).Count(&orders).Error)
			require.NoError(t, clean.Model(&repository.OutboxTable{}).Where("payload->>'sagaId' = ?", sagaID).Count(&events).Error)
			assert.Zero(t, orders)
			assert.Zero(t, events)
		})
	}
}

func TestCreateOrder_UsesTheLegacyUserHeaderAndNoIdentityWhenAbsent(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUser, "legacy-user")
	order := newOrder(uuid.NewString(), t0)

	_, err := repo.CreateOrder(ctx, order, eventFor)

	require.NoError(t, err)
	var row repository.OutboxTable
	require.NoError(t, db.First(&row, "payload->>'sagaId' = ?", order.SagaID).Error)
	assert.JSONEq(t, `{"user":"legacy-user","X-User-ID":"legacy-user"}`, string(row.Headers))
}

func TestGetOrder(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)

	got, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, order.ID, got.ID)
	assert.True(t, t0.Equal(got.CreatedAt))

	_, err = repo.GetOrder(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	failWhen(t, db, "query", "product_orders")
	_, err = repo.GetOrder(context.Background(), order.ID)
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "db get order failed")
}

func TestListOrders_NewestFirstWithPaging(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec("DELETE FROM product_orders").Error)
	repo := repository.NewRepository(db)
	var ids []string
	for i := range 3 {
		o := newOrder(uuid.NewString(), t0.Add(time.Duration(i)*time.Minute))
		_, err := repo.CreateOrder(context.Background(), o, eventFor)
		require.NoError(t, err)
		ids = append(ids, o.ID)
	}

	all, err := repo.ListOrders(context.Background(), domain.OrderFilter{}, 0, 10)
	require.NoError(t, err)
	require.Len(t, all, 3)
	assert.Equal(t, []string{ids[2], ids[1], ids[0]}, []string{all[0].ID, all[1].ID, all[2].ID})

	page, err := repo.ListOrders(context.Background(), domain.OrderFilter{}, 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.Equal(t, ids[1], page[0].ID)

	failWhen(t, db, "query", "product_orders")
	_, err = repo.ListOrders(context.Background(), domain.OrderFilter{}, 0, 10)
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "db list orders failed")
}

func TestListOrders_FiltersByKindFulfilmentAndAge(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Exec("DELETE FROM product_orders").Error)
	repo := repository.NewRepository(db)
	store := func(minute int, kind, fulfilment string) string {
		o := newOrder(uuid.NewString(), t0.Add(time.Duration(minute)*time.Minute))
		_, err := repo.CreateOrder(context.Background(), o, eventFor)
		require.NoError(t, err)
		require.NoError(t, db.Exec(`UPDATE product_orders SET kind = ? WHERE id = ?`, kind, o.ID).Error)
		if fulfilment != "" {
			require.NoError(t, db.Exec(`UPDATE product_orders SET fulfilment_service_order_id = ?, fulfilment_state = ?, fulfilment_at = now() WHERE id = ?`,
				uuid.NewString(), fulfilment, o.ID).Error)
		}
		return o.ID
	}
	purchaseNone := store(0, domain.KindPurchase, "")
	purchaseFailed := store(1, domain.KindPurchase, domain.FulfilmentFailed)
	termAck := store(2, domain.KindTermination, domain.FulfilmentAcknowledged)
	termInProgress := store(3, domain.KindTermination, domain.FulfilmentInProgress)
	termFailed := store(4, domain.KindTermination, domain.FulfilmentFailed)
	termDone := store(5, domain.KindTermination, domain.FulfilmentCompleted)

	ids := func(f domain.OrderFilter) []string {
		got, err := repo.ListOrders(context.Background(), f, 0, 50)
		require.NoError(t, err)
		out := make([]string, len(got))
		for i, o := range got {
			out[i] = o.ID
		}
		return out
	}
	assert.Len(t, ids(domain.OrderFilter{}), 6)
	assert.Equal(t, []string{termDone, termFailed, termInProgress, termAck}, ids(domain.OrderFilter{Kind: domain.KindTermination}))
	assert.Equal(t, []string{termFailed}, ids(domain.OrderFilter{Kind: domain.KindTermination, Fulfilment: domain.FulfilmentFailed}))
	assert.Equal(t, []string{termInProgress, termAck}, ids(domain.OrderFilter{Kind: domain.KindTermination, Fulfilment: domain.FulfilmentOpen}))
	assert.Equal(t, []string{termInProgress, termAck, purchaseNone}, ids(domain.OrderFilter{Fulfilment: domain.FulfilmentOpen}))
	assert.Equal(t, []string{purchaseFailed, purchaseNone}, ids(domain.OrderFilter{Kind: domain.KindPurchase, Before: t0.Add(2 * time.Minute)}))
	assert.Equal(t, []string{termAck}, ids(domain.OrderFilter{Kind: domain.KindTermination, Fulfilment: domain.FulfilmentOpen, Before: t0.Add(3 * time.Minute)}))
}

func TestOutboxStatusDefaultMatchesTheDomainConstant(t *testing.T) {
	db := setupDB(t)
	id := uuid.NewString()
	require.NoError(t, db.Exec("INSERT INTO outbox_events (id, topic, payload) VALUES (?, 't', '{}')", id).Error)
	var status string
	require.NoError(t, db.Raw("SELECT status FROM outbox_events WHERE id = ?", id).Scan(&status).Error)
	assert.Equal(t, domain.OutboxStatusPending, status)
}

func cancelEvent(sagaID, orderID string) func(domain.ProductOrder, string) domain.OutboxEvent {
	return func(o domain.ProductOrder, result string) domain.OutboxEvent {
		payload, _ := json.Marshal(map[string]string{"sagaId": sagaID, "orderId": orderID, "customerId": o.CustomerID, "result": result})
		return domain.OutboxEvent{ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCancelled, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
	}
}

func answers(t *testing.T, db *gorm.DB, sagaID string) []string {
	t.Helper()
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'sagaId' = ?", rabbitmq.EvtOrderManagementCancelled, sagaID).Order("created_at, id").Find(&rows).Error)
	var results []string
	for _, r := range rows {
		var p struct {
			Result string `json:"result"`
		}
		require.NoError(t, json.Unmarshal(r.Payload, &p))
		results = append(results, p.Result)
	}
	return results
}

func TestCancelOrder_CancelsOnceThenAnswersAlreadyCancelled(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|u1")

	require.NoError(t, repo.CancelOrder(ctx, order.ID, t0.Add(time.Hour), cancelEvent(order.SagaID, order.ID)))
	got, err := repo.GetOrder(ctx, order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCancelled, got.State)
	var firstUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&firstUpdate).Error)
	assert.True(t, firstUpdate.Equal(t0.Add(time.Hour)), "updated_at is the time the caller passed, not the wall clock")

	require.NoError(t, repo.CancelOrder(ctx, order.ID, t0.Add(2*time.Hour), cancelEvent(order.SagaID, order.ID)))

	assert.Equal(t, []string{"cancelled", "already_cancelled"}, answers(t, db, order.SagaID))
	var secondUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&secondUpdate).Error)
	assert.True(t, firstUpdate.Equal(secondUpdate), "a repeated cancel changes nothing")
	var auditUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'U' AND new_data->>'id' = ?`, order.ID).Scan(&auditUser).Error)
	assert.Equal(t, "auth0|u1", auditUser, "the cancel is audited as the commanding user")
}

// The answer is built with the stored order (so the event carries its customer), also for a repeat;
// for an unknown order there is none.
func TestCancelOrder_AnswerReceivesTheStoredOrderOrNoneWhenUnknown(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)
	var customers []string
	capture := func(o domain.ProductOrder, result string) domain.OutboxEvent {
		customers = append(customers, result+":"+o.CustomerID)
		return cancelEvent(order.SagaID, order.ID)(o, result)
	}

	require.NoError(t, repo.CancelOrder(context.Background(), order.ID, t0, capture))
	require.NoError(t, repo.CancelOrder(context.Background(), order.ID, t0, capture))
	require.NoError(t, repo.CancelOrder(context.Background(), uuid.NewString(), t0, capture))

	assert.Equal(t, []string{"cancelled:" + order.CustomerID, "already_cancelled:" + order.CustomerID, "not_found:"}, customers)
	assert.NotEmpty(t, order.CustomerID)
}

func TestCancelOrder_AnUnknownOrderIsAnsweredNotFoundAndNotRemembered(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	sagaID, orderID := uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.CancelOrder(context.Background(), orderID, t0, cancelEvent(sagaID, orderID)))

	assert.Equal(t, []string{"not_found"}, answers(t, db, sagaID))
	var orders int64
	require.NoError(t, db.Model(&repository.OrderTable{}).Where("id = ?", orderID).Count(&orders).Error)
	assert.Zero(t, orders, "no tombstone")
}

func TestCancelOrder_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct {
		name, kind, needle string
		existing           bool
	}{
		{"user setting", "raw", "set_config", true},
		{"update", "update", "product_orders", true},
		{"existence check", "query", "product_orders", false},
		{"outbox insert", "create", "outbox_events", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db)
			order := newOrder(uuid.NewString(), t0)
			orderID := uuid.NewString()
			if tc.existing {
				_, err := repo.CreateOrder(context.Background(), order, eventFor)
				require.NoError(t, err)
				orderID = order.ID
			}
			failWhen(t, db, tc.kind, tc.needle)

			err := repo.CancelOrder(context.Background(), orderID, t0, cancelEvent(order.SagaID, orderID))

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db cancel order failed")
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			assert.Empty(t, answers(t, clean, order.SagaID))
			if tc.existing {
				var state string
				require.NoError(t, clean.Raw(`SELECT state FROM product_orders WHERE id = ?`, orderID).Scan(&state).Error)
				assert.Equal(t, domain.StateAcknowledged, state, "the order is not cancelled without its answer")
			}
		})
	}
}

// errRollback aborts a test transaction on purpose so its DDL never reaches the shared database.
var errRollback = errors.New("rollback test transaction")

// The planner's choice between idx_outbox_pending_saga and idx_outbox_status depends on table
// statistics and on rows other tests left behind, so the plan itself is not asserted as-is. Inside a
// rolled-back transaction every other secondary index on outbox_events is dropped and seq scans are
// disabled: the planner can then only pick idx_outbox_pending_saga, and does so exactly when the
// index exists and its predicate and columns match the lookup.
func TestPendingReplyLookup_UsesThePartialIndex(t *testing.T) {
	db := setupDB(t)
	var planJSON string
	err := db.Transaction(func(tx *gorm.DB) error {
		var others []string
		if err := tx.Raw(`SELECT indexname FROM pg_indexes WHERE tablename = 'outbox_events' AND indexname <> 'idx_outbox_pending_saga' AND indexname NOT LIKE '%_pkey'`).Scan(&others).Error; err != nil {
			return err
		}
		for _, name := range others {
			if err := tx.Exec(`DROP INDEX "` + name + `"`).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
			return err
		}
		if err := tx.Raw(`EXPLAIN (FORMAT JSON) SELECT count(*) FROM outbox_events WHERE topic = 'x' AND status = 'PENDING' AND payload->>'sagaId' = 'y'`).Scan(&planJSON).Error; err != nil {
			return err
		}
		return errRollback
	})
	require.ErrorIs(t, err, errRollback)
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	require.NoError(t, json.Unmarshal([]byte(planJSON), &plans))
	require.Len(t, plans, 1)
	conds := indexConds(plans[0].Plan, "idx_outbox_pending_saga")
	require.NotEmpty(t, conds, "the plan must scan idx_outbox_pending_saga: %s", planJSON)
	// Postgres prints the expression as (payload ->> 'sagaId'::text); an index on another
	// payload key would be used for topic only and leave sagaId as a filter.
	assert.Contains(t, strings.Join(conds, " "), "payload ->> 'sagaId'", "sagaId must be an Index Cond, not a filter")
}

// indexConds collects the Index Cond of every node in the plan tree scanning the named index.
func indexConds(node map[string]any, index string) []string {
	var out []string
	if name, _ := node["Index Name"].(string); name == index {
		if cond, ok := node["Index Cond"].(string); ok {
			out = append(out, cond)
		}
	}
	children, _ := node["Plans"].([]any)
	for _, c := range children {
		if child, ok := c.(map[string]any); ok {
			out = append(out, indexConds(child, index)...)
		}
	}
	return out
}

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(status string, at time.Time) string {
		id := uuid.NewString()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: id, Topic: rabbitmq.EvtOrderManagementCreated, Payload: []byte(`{}`), Status: status, CreatedAt: at,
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

func completedEvent(sagaID, orderID string) func(domain.ProductOrder) domain.OutboxEvent {
	return func(o domain.ProductOrder) domain.OutboxEvent {
		payload, _ := json.Marshal(map[string]string{"sagaId": sagaID, "orderId": orderID, "customerId": o.CustomerID, "state": o.State})
		return domain.OutboxEvent{ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCompleted, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
	}
}

func completions(t *testing.T, db *gorm.DB, sagaID string) []repository.OutboxTable {
	t.Helper()
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'sagaId' = ?", rabbitmq.EvtOrderManagementCompleted, sagaID).Order("created_at, id").Find(&rows).Error)
	return rows
}

func TestCompleteOrder_CompletesOnceThenAnswersAlreadyCompleted(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|u1")

	result, err := repo.CompleteOrder(ctx, order.ID, t0.Add(time.Hour), completedEvent(order.SagaID, order.ID))
	require.NoError(t, err)
	assert.Equal(t, domain.CompleteResultCompleted, result)
	got, err := repo.GetOrder(ctx, order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	var firstUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&firstUpdate).Error)
	assert.True(t, firstUpdate.Equal(t0.Add(time.Hour)))

	result, err = repo.CompleteOrder(ctx, order.ID, t0.Add(2*time.Hour), completedEvent(order.SagaID, order.ID))
	require.NoError(t, err)
	assert.Equal(t, domain.CompleteResultAlreadyCompleted, result)

	rows := completions(t, db, order.SagaID)
	require.Len(t, rows, 1, "a redelivery queues no second event")
	assert.JSONEq(t, `{"sagaId":"`+order.SagaID+`","orderId":"`+order.ID+`","customerId":"cust-1","state":"completed"}`, string(rows[0].Payload))
	assert.JSONEq(t, `{"user":"auth0|u1","X-User-ID":"auth0|u1"}`, string(rows[0].Headers))
	var secondUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&secondUpdate).Error)
	assert.True(t, firstUpdate.Equal(secondUpdate))
	var auditUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'U' AND new_data->>'id' = ?`, order.ID).Scan(&auditUser).Error)
	assert.Equal(t, "auth0|u1", auditUser)
}

func TestCompleteOrder_ACancelledOrderIsNeverCompleted(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)
	require.NoError(t, repo.CancelOrder(context.Background(), order.ID, t0, cancelEvent(order.SagaID, order.ID)))

	result, err := repo.CompleteOrder(context.Background(), order.ID, t0, completedEvent(order.SagaID, order.ID))

	require.NoError(t, err)
	assert.Equal(t, domain.CompleteResultCancelled, result)
	assert.Empty(t, completions(t, db, order.SagaID))
	got, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCancelled, got.State)
}

func TestCompleteOrder_AnUnknownOrderIsNotFound(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))

	_, err := repo.CompleteOrder(context.Background(), uuid.NewString(), t0, completedEvent("s", "o"))

	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCompleteOrder_ConcurrentDeliveriesQueueOneEvent(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.CompleteOrder(context.Background(), order.ID, t0, completedEvent(order.SagaID, order.ID))
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	assert.Len(t, completions(t, db, order.SagaID), 1)
}

func TestCompleteOrder_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"lock", "query", "product_orders"},
		{"update", "update", "product_orders"},
		{"outbox insert", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db)
			order := newOrder(uuid.NewString(), t0)
			_, err := repo.CreateOrder(context.Background(), order, eventFor)
			require.NoError(t, err)
			failWhen(t, db, tc.kind, tc.needle)

			_, err = repo.CompleteOrder(context.Background(), order.ID, t0, completedEvent(order.SagaID, order.ID))

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db complete order failed")
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			assert.Empty(t, completions(t, clean, order.SagaID))
			var state string
			require.NoError(t, clean.Raw(`SELECT state FROM product_orders WHERE id = ?`, order.ID).Scan(&state).Error)
			assert.Equal(t, domain.StateAcknowledged, state)
		})
	}
}

func newHeldOrder(sagaID string, at time.Time) domain.ProductOrder {
	return domain.NewHeldOrder(domain.HoldCommand{CreateCommand: domain.CreateCommand{
		SagaID: sagaID, CartID: "cart-1", CustomerID: "cust-1", Cart: []byte(`{"items":[]}`),
	}}, at)
}

func reviewEvent(o domain.ProductOrder, result string) domain.OutboxEvent {
	payload, _ := json.Marshal(map[string]string{"sagaId": o.SagaID, "orderId": o.ID, "state": o.State, "result": result})
	return domain.OutboxEvent{ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementReviewed, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
}

// reviews returns "<result>:<state of the order in the answer>" of every answer queued for the saga.
func reviews(t *testing.T, db *gorm.DB, sagaID string) []string {
	t.Helper()
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'sagaId' = ?", rabbitmq.EvtOrderManagementReviewed, sagaID).Order("created_at, id").Find(&rows).Error)
	var out []string
	for _, r := range rows {
		var p struct{ Result, State string }
		require.NoError(t, json.Unmarshal(r.Payload, &p))
		out = append(out, p.Result+":"+p.State)
	}
	return out
}

func orderState(t *testing.T, db *gorm.DB, id string) string {
	t.Helper()
	var state string
	require.NoError(t, db.Raw(`SELECT state FROM product_orders WHERE id = ?`, id).Scan(&state).Error)
	return state
}

func TestCreateOrder_AHeldOrderIsStoredHeld(t *testing.T) {
	db := setupDB(t)
	order := newHeldOrder(uuid.NewString(), t0)

	got, err := repository.NewRepository(db).CreateOrder(context.Background(), order, eventFor)

	require.NoError(t, err)
	assert.Equal(t, domain.StateHeld, got.State)
	assert.Equal(t, domain.StateHeld, orderState(t, db, order.ID))
}

func TestReviewOrder_ApprovalResumesTheHeldOrderOnceAndIsAnsweredEveryTime(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newHeldOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "operator")

	require.NoError(t, repo.ReviewOrder(ctx, order.ID, domain.DecisionApproved, t0.Add(time.Hour), reviewEvent))
	assert.Equal(t, domain.StateInProgress, orderState(t, db, order.ID))
	var firstUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&firstUpdate).Error)
	assert.True(t, firstUpdate.Equal(t0.Add(time.Hour)), "updated_at is the time the caller passed")

	require.NoError(t, repo.ReviewOrder(ctx, order.ID, domain.DecisionApproved, t0.Add(2*time.Hour), reviewEvent))
	require.NoError(t, repo.ReviewOrder(ctx, order.ID, domain.DecisionRejected, t0.Add(3*time.Hour), reviewEvent))

	assert.Equal(t, []string{"applied:inProgress", "already_applied:inProgress", "conflict:inProgress"}, reviews(t, db, order.SagaID))
	assert.Equal(t, domain.StateInProgress, orderState(t, db, order.ID), "the opposite decision changes nothing")
	var secondUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&secondUpdate).Error)
	assert.True(t, firstUpdate.Equal(secondUpdate), "a repeat changes nothing")
	var auditUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'U' AND new_data->>'id' = ?`, order.ID).Scan(&auditUser).Error)
	assert.Equal(t, "operator", auditUser)
}

func TestReviewOrder_RejectionIsTerminalAndNeverCompletedOrCancelled(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newHeldOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)

	require.NoError(t, repo.ReviewOrder(context.Background(), order.ID, domain.DecisionRejected, t0, reviewEvent))
	require.NoError(t, repo.ReviewOrder(context.Background(), order.ID, domain.DecisionRejected, t0, reviewEvent))
	require.NoError(t, repo.ReviewOrder(context.Background(), order.ID, domain.DecisionApproved, t0, reviewEvent))

	assert.Equal(t, []string{"applied:rejected", "already_applied:rejected", "conflict:rejected"}, reviews(t, db, order.SagaID))
	result, err := repo.CompleteOrder(context.Background(), order.ID, t0, completedEvent(order.SagaID, order.ID))
	require.NoError(t, err)
	assert.Equal(t, domain.CompleteResultRejected, result)
	assert.Empty(t, completions(t, db, order.SagaID))
	require.NoError(t, repo.CancelOrder(context.Background(), order.ID, t0, cancelEvent(order.SagaID, order.ID)))
	assert.Equal(t, []string{"already_cancelled"}, answers(t, db, order.SagaID))
	assert.Equal(t, domain.StateRejected, orderState(t, db, order.ID))
}

func TestReviewOrder_AnApprovedOrderCompletesAndAnOrderThatWasNeverHeldIsAConflict(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	held := newHeldOrder(uuid.NewString(), t0)
	plain := newOrder(uuid.NewString(), t0)
	for _, o := range []domain.ProductOrder{held, plain} {
		_, err := repo.CreateOrder(context.Background(), o, eventFor)
		require.NoError(t, err)
	}
	require.NoError(t, repo.ReviewOrder(context.Background(), held.ID, domain.DecisionApproved, t0, reviewEvent))
	result, err := repo.CompleteOrder(context.Background(), held.ID, t0, completedEvent(held.SagaID, held.ID))
	require.NoError(t, err)
	assert.Equal(t, domain.CompleteResultCompleted, result, "an approved (inProgress) order completes with its saga")

	require.NoError(t, repo.ReviewOrder(context.Background(), held.ID, domain.DecisionApproved, t0, reviewEvent))
	require.NoError(t, repo.ReviewOrder(context.Background(), plain.ID, domain.DecisionApproved, t0, reviewEvent))

	assert.Equal(t, []string{"applied:inProgress", "already_applied:completed"}, reviews(t, db, held.SagaID))
	assert.Equal(t, []string{"conflict:acknowledged"}, reviews(t, db, plain.SagaID))
}

func TestReviewOrder_AnUnknownOrderIsNotFoundAndAnswersNothing(t *testing.T) {
	db := setupDB(t)

	err := repository.NewRepository(db).ReviewOrder(context.Background(), uuid.NewString(), domain.DecisionApproved, t0, reviewEvent)

	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestReviewOrder_ConcurrentApprovalsApplyOnce(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	order := newHeldOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, repo.ReviewOrder(context.Background(), order.ID, domain.DecisionApproved, t0, reviewEvent))
		}()
	}
	wg.Wait()

	got := reviews(t, db, order.SagaID)
	require.Len(t, got, 5)
	applied := 0
	for _, g := range got {
		if strings.HasPrefix(g, "applied:") {
			applied++
		}
	}
	assert.Equal(t, 1, applied, "exactly one delivery moves the order: %v", got)
}

func TestReviewOrder_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"lock", "query", "product_orders"},
		{"update", "update", "product_orders"},
		{"outbox insert", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db)
			order := newHeldOrder(uuid.NewString(), t0)
			_, err := repo.CreateOrder(context.Background(), order, eventFor)
			require.NoError(t, err)
			failWhen(t, db, tc.kind, tc.needle)

			err = repo.ReviewOrder(context.Background(), order.ID, domain.DecisionApproved, t0, reviewEvent)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db review order failed")
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			assert.Empty(t, reviews(t, clean, order.SagaID))
			assert.Equal(t, domain.StateHeld, orderState(t, clean, order.ID))
		})
	}
}

func TestCreateOrder_ACartWithAOneTimeFeeIsPersistedWhole(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	sagaID := uuid.NewString()
	cart := `{"sagaId":"` + sagaID + `","items":[{"offeringId":"o1","quantity":1,"itemPrice":[{"priceType":"recurring","unitPrice":50},{"priceType":"oneTime","unitPrice":99,"taxRate":0.2}]}],
		"cartTotalPrice":[{"priceType":"recurring","amount":60},{"priceType":"oneTime","amount":118.8,"netAmount":99,"taxAmount":19.8}]}`
	order := domain.NewOrder(domain.CreateCommand{SagaID: sagaID, CartID: "cart-1", Cart: []byte(cart)}, t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)

	got, err := repo.GetOrder(context.Background(), order.ID)

	require.NoError(t, err)
	assert.JSONEq(t, cart, string(got.Cart), "the oneTime entries of the items and of the total are stored as received")
}

func fulfilCmd(order domain.ProductOrder, so, state string, at time.Time) domain.FulfilmentCommand {
	return domain.FulfilmentCommand{ServiceOrderID: so, OrderID: order.ID, State: state, At: at}
}

func fulfilChanged(o domain.ProductOrder, previous string) domain.OutboxEvent {
	payload, _ := json.Marshal(map[string]string{"sagaId": o.SagaID, "orderId": o.ID, "state": o.State, "fulfilmentState": o.Fulfilment.State, "previous": previous, "reason": o.Fulfilment.Reason})
	return domain.OutboxEvent{ID: uuid.NewString(), Topic: domain.EvtFulfilmentChanged, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
}

func fulfilments(t *testing.T, db *gorm.DB, sagaID string) []repository.OutboxTable {
	t.Helper()
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'sagaId' = ?", domain.EvtFulfilmentChanged, sagaID).Order("created_at, id").Find(&rows).Error)
	return rows
}

func storedOrder(t *testing.T, db *gorm.DB) (ports.Repository, domain.ProductOrder) {
	t.Helper()
	repo := repository.NewRepository(db)
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)
	return repo, order
}

func TestRecordFulfilment_RecordsEachForwardStateOnceAndNeverTouchesTheOrderState(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	_, err := repo.CompleteOrder(context.Background(), order.ID, t0, completedEvent(order.SagaID, order.ID))
	require.NoError(t, err)
	so := uuid.NewString()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|u1")

	got := map[string]string{}
	for i, state := range []string{"acknowledged", "inProgress", "failed"} {
		cmd := fulfilCmd(order, so, state, t0.Add(time.Duration(i+1)*time.Minute))
		cmd.Reason = map[bool]string{true: "no capacity"}[state == "failed"]
		result, err := repo.RecordFulfilment(ctx, cmd, t0.Add(time.Hour), fulfilChanged)
		require.NoError(t, err)
		got[state] = result
	}

	assert.Equal(t, map[string]string{"acknowledged": "applied", "inProgress": "applied", "failed": "applied"}, got)
	stored, err := repo.GetOrder(ctx, order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, stored.State, "the product order's own state is untouched")
	require.NotNil(t, stored.Fulfilment)
	assert.Equal(t, domain.Fulfilment{ServiceOrderID: so, State: "failed", Reason: "no capacity", At: t0.Add(3 * time.Minute)}, *stored.Fulfilment)
	assert.True(t, stored.Fulfilment.Fallout())

	rows := fulfilments(t, db, order.SagaID)
	require.Len(t, rows, 3)
	var previous []string
	for _, r := range rows {
		var p map[string]string
		require.NoError(t, json.Unmarshal(r.Payload, &p))
		assert.Equal(t, "completed", p["state"])
		previous = append(previous, p["previous"])
	}
	assert.ElementsMatch(t, []string{"", "acknowledged", "inProgress"}, previous)
	assert.JSONEq(t, `{"user":"auth0|u1","X-User-ID":"auth0|u1"}`, string(rows[0].Headers))
	var auditUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'U' AND new_data->>'fulfilment_state' = 'failed' AND new_data->>'id' = ?`, order.ID).Scan(&auditUser).Error)
	assert.Equal(t, "auth0|u1", auditUser)
}

func TestRecordFulfilment_RedeliveryAndOutOfOrderEventsChangeAndQueueNothing(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	so := uuid.NewString()
	record := func(state string) string {
		result, err := repo.RecordFulfilment(context.Background(), fulfilCmd(order, so, state, t0), t0, fulfilChanged)
		require.NoError(t, err)
		return result
	}

	// The inProgress event overtakes the acknowledged one.
	assert.Equal(t, domain.FulfilmentApplied, record("inProgress"))
	assert.Equal(t, domain.FulfilmentStale, record("acknowledged"), "an older state arriving late is ignored")
	assert.Equal(t, domain.FulfilmentDuplicate, record("inProgress"), "a redelivery")
	assert.Equal(t, domain.FulfilmentApplied, record("completed"))
	assert.Equal(t, domain.FulfilmentDuplicate, record("completed"))
	assert.Equal(t, domain.FulfilmentStale, record("inProgress"))
	assert.Equal(t, domain.FulfilmentStale, record("failed"), "a final state is never replaced")
	other, err := repo.RecordFulfilment(context.Background(), fulfilCmd(order, uuid.NewString(), "completed", t0), t0, fulfilChanged)
	require.NoError(t, err)
	assert.Equal(t, domain.FulfilmentStale, other, "another service order does not take over")

	stored, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.FulfilmentCompleted, stored.Fulfilment.State)
	assert.Equal(t, so, stored.Fulfilment.ServiceOrderID)
	assert.Empty(t, stored.Fulfilment.Reason)
	assert.Len(t, fulfilments(t, db, order.SagaID), 2, "one notification per recorded state")
}

// A failed service order is final, and the retry Service Ordering places when the fallout ticket is
// resolved is a new service order of the same product order: its (newer) states replace the failure
// and are announced, while the failed order's own events delivered again change nothing.
func TestRecordFulfilment_ARetryOfAFailedServiceOrderReplacesTheFailure(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	first, retry := uuid.NewString(), uuid.NewString()
	record := func(so, state string, at time.Time) string {
		result, err := repo.RecordFulfilment(context.Background(), fulfilCmd(order, so, state, at), t0, fulfilChanged)
		require.NoError(t, err)
		return result
	}
	assert.Equal(t, domain.FulfilmentApplied, record(first, "acknowledged", t0))
	assert.Equal(t, domain.FulfilmentApplied, record(first, "failed", t0.Add(time.Minute)))

	assert.Equal(t, domain.FulfilmentApplied, record(retry, "acknowledged", t0.Add(time.Hour)), "the retry is newer")
	assert.Equal(t, domain.FulfilmentStale, record(first, "failed", t0.Add(time.Minute)), "the first order's event delivered again")
	assert.Equal(t, domain.FulfilmentApplied, record(retry, "completed", t0.Add(2*time.Hour)))

	stored, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, retry, stored.Fulfilment.ServiceOrderID)
	assert.Equal(t, domain.FulfilmentCompleted, stored.Fulfilment.State)
	assert.False(t, stored.Fulfilment.Fallout(), "the fallout is over")
	assert.Len(t, fulfilments(t, db, order.SagaID), 4, "acknowledged, failed, the retry's acknowledged and completed")
}

func TestRecordFulfilment_AnOrderWithoutAReportHasNoFulfilmentAndAnUnknownOrderIsNotFound(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	stored, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.Fulfilment)

	_, err = repo.RecordFulfilment(context.Background(), domain.FulfilmentCommand{ServiceOrderID: uuid.NewString(), OrderID: uuid.NewString(), State: "inProgress", At: t0}, t0, fulfilChanged)

	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// Concurrent deliveries of every event, in both orders, end in the final state with one
// notification per state: the row lock makes each see what the previous recorded.
func TestRecordFulfilment_ConcurrentDeliveriesRecordEachStateOnce(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	so := uuid.NewString()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		for _, state := range []string{"completed", "inProgress", "acknowledged"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := repo.RecordFulfilment(context.Background(), fulfilCmd(order, so, state, t0), t0, fulfilChanged)
				assert.NoError(t, err)
			}()
		}
	}
	wg.Wait()

	stored, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.FulfilmentCompleted, stored.Fulfilment.State)
	rows := fulfilments(t, db, order.SagaID)
	seen := map[string]int{}
	for _, r := range rows {
		var p map[string]string
		require.NoError(t, json.Unmarshal(r.Payload, &p))
		seen[p["fulfilmentState"]]++
	}
	assert.Equal(t, 1, seen["completed"])
	assert.LessOrEqual(t, seen["inProgress"], 1)
	assert.LessOrEqual(t, seen["acknowledged"], 1)
}

func TestRecordFulfilment_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"lock", "query", "product_orders"},
		{"update", "update", "product_orders"},
		{"outbox insert", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo, order := storedOrder(t, db)
			failWhen(t, db, tc.kind, tc.needle)

			_, err := repo.RecordFulfilment(context.Background(), fulfilCmd(order, uuid.NewString(), "inProgress", t0), t0, fulfilChanged)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db record fulfilment failed")
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			assert.Empty(t, fulfilments(t, clean, order.SagaID))
			var state *string
			require.NoError(t, clean.Raw(`SELECT fulfilment_state FROM product_orders WHERE id = ?`, order.ID).Scan(&state).Error)
			assert.Nil(t, state)
		})
	}
}

// The fulfilment columns are set together or not at all, and only to a service order state.
// The flag of the latest applied event stands: an acknowledged order with nothing to fulfil is
// recorded as such, and the next state (an operator took the order) replaces it.
func TestRecordFulfilment_NothingToFulfilIsRecordedAndReplacedByTheNextState(t *testing.T) {
	db := setupDB(t)
	repo, order := completedOrder(t, db)
	so := uuid.NewString()
	ctx := context.Background()

	cmd := fulfilCmd(order, so, "acknowledged", t0.Add(time.Minute))
	cmd.NothingToFulfil = true
	result, err := repo.RecordFulfilment(ctx, cmd, t0.Add(time.Hour), fulfilChanged)
	require.NoError(t, err)
	assert.Equal(t, domain.FulfilmentApplied, result)
	stored, err := repo.GetOrder(ctx, order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.Fulfilment{ServiceOrderID: so, State: "acknowledged", NothingToFulfil: true, At: t0.Add(time.Minute)}, *stored.Fulfilment)

	result, err = repo.RecordFulfilment(ctx, fulfilCmd(order, so, "inProgress", t0.Add(2*time.Minute)), t0.Add(time.Hour), fulfilChanged)
	require.NoError(t, err)
	assert.Equal(t, domain.FulfilmentApplied, result)
	stored, err = repo.GetOrder(ctx, order.ID)
	require.NoError(t, err)
	assert.False(t, stored.Fulfilment.NothingToFulfil)
}

func TestFulfilmentColumns_AreConstrained(t *testing.T) {
	db := setupDB(t)
	_, order := storedOrder(t, db)

	partial := db.Exec(`UPDATE product_orders SET fulfilment_state = 'inProgress' WHERE id = ?`, order.ID).Error
	assert.ErrorContains(t, partial, "product_orders_fulfilment_all_or_none")
	unknown := db.Exec(`UPDATE product_orders SET fulfilment_service_order_id = ?, fulfilment_state = 'held', fulfilment_at = now() WHERE id = ?`, uuid.NewString(), order.ID).Error
	assert.ErrorContains(t, unknown, "product_orders_fulfilment_state_valid")
}

// requestCancelEvent builds the event like the use case: the order's own saga and customer.
func requestCancelEvent(o domain.ProductOrder, result string) domain.OutboxEvent {
	payload, _ := json.Marshal(map[string]string{"sagaId": o.SagaID, "orderId": o.ID, "customerId": o.CustomerID, "result": result})
	return domain.OutboxEvent{ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCancelled, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
}

func completedOrder(t *testing.T, db *gorm.DB) (ports.Repository, domain.ProductOrder) {
	t.Helper()
	repo, order := storedOrder(t, db)
	_, err := repo.CompleteOrder(context.Background(), order.ID, t0, completedEvent(order.SagaID, order.ID))
	require.NoError(t, err)
	return repo, order
}

func TestRequestCancel_CancelsACompletedOrderOnceAndQueuesTheEventInTheSameTransaction(t *testing.T) {
	db := setupDB(t)
	repo, order := completedOrder(t, db)
	ctx := context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|u1"), rabbitmq.ContextKeyCorrelationID, "corr-1")

	first, err := repo.RequestCancel(ctx, order.ID, t0.Add(time.Hour), requestCancelEvent)
	require.NoError(t, err)
	var firstUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&firstUpdate).Error)
	second, err := repo.RequestCancel(ctx, order.ID, t0.Add(2*time.Hour), requestCancelEvent)
	require.NoError(t, err)

	assert.Equal(t, domain.CancelResultCancelled, first)
	assert.Equal(t, domain.CancelResultAlreadyCancelled, second)
	got, err := repo.GetOrder(ctx, order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCancelled, got.State)
	assert.True(t, firstUpdate.Equal(t0.Add(time.Hour)), "updated_at is the time the caller passed")
	var secondUpdate time.Time
	require.NoError(t, db.Raw(`SELECT updated_at FROM product_orders WHERE id = ?`, order.ID).Scan(&secondUpdate).Error)
	assert.True(t, firstUpdate.Equal(secondUpdate), "a repeat changes nothing")

	assert.Equal(t, []string{"cancelled", "already_cancelled"}, answers(t, db, order.SagaID))
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'sagaId' = ?", rabbitmq.EvtOrderManagementCancelled, order.SagaID).Find(&rows).Error)
	for _, r := range rows {
		assert.JSONEq(t, `{"user":"auth0|u1","X-User-ID":"auth0|u1","X-Correlation-ID":"corr-1"}`, string(r.Headers))
		assert.Contains(t, string(r.Payload), `"customerId": "`+order.CustomerID+`"`)
	}
	var auditUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'U' AND new_data->>'state' = 'cancelled' AND new_data->>'id' = ?`, order.ID).Scan(&auditUser).Error)
	assert.Equal(t, "auth0|u1", auditUser)
}

func TestRequestCancel_AServiceOrderThatIsNotCompletedDoesNotHoldTheCancelBack(t *testing.T) {
	for _, state := range []string{"acknowledged", "inProgress", "failed"} {
		t.Run(state, func(t *testing.T) {
			db := setupDB(t)
			repo, order := completedOrder(t, db)
			_, err := repo.RecordFulfilment(context.Background(), fulfilCmd(order, uuid.NewString(), state, t0.Add(time.Minute)), t0, fulfilChanged)
			require.NoError(t, err)

			result, err := repo.RequestCancel(context.Background(), order.ID, t0, requestCancelEvent)

			require.NoError(t, err)
			assert.Equal(t, domain.CancelResultCancelled, result)
		})
	}
}

func TestRequestCancel_RefusesWhatItDoesNotApplyToAndChangesAndQueuesNothing(t *testing.T) {
	setups := map[string]func(t *testing.T, db *gorm.DB) (ports.Repository, domain.ProductOrder){
		"acknowledged": func(t *testing.T, db *gorm.DB) (ports.Repository, domain.ProductOrder) { return storedOrder(t, db) },
		"held": func(t *testing.T, db *gorm.DB) (ports.Repository, domain.ProductOrder) {
			repo := repository.NewRepository(db)
			o := domain.NewHeldOrder(domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: uuid.NewString(), CartID: "c", CustomerID: "u", Cart: []byte(`{}`)}}, t0)
			_, err := repo.CreateOrder(context.Background(), o, eventFor)
			require.NoError(t, err)
			return repo, o
		},
		"completed service order": func(t *testing.T, db *gorm.DB) (ports.Repository, domain.ProductOrder) {
			repo, order := completedOrder(t, db)
			_, err := repo.RecordFulfilment(context.Background(), fulfilCmd(order, uuid.NewString(), "completed", t0.Add(time.Minute)), t0, fulfilChanged)
			require.NoError(t, err)
			return repo, order
		},
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			db := setupDB(t)
			repo, order := setup(t, db)
			var before string
			require.NoError(t, db.Raw(`SELECT state FROM product_orders WHERE id = ?`, order.ID).Scan(&before).Error)

			_, err := repo.RequestCancel(context.Background(), order.ID, t0, requestCancelEvent)

			require.ErrorIs(t, err, domain.ErrNotCancellable)
			var after string
			require.NoError(t, db.Raw(`SELECT state FROM product_orders WHERE id = ?`, order.ID).Scan(&after).Error)
			assert.Equal(t, before, after)
			assert.Empty(t, answers(t, db, order.SagaID))
		})
	}
}

func TestRequestCancel_AnUnknownOrderIsNotFoundAndQueuesNothing(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	var queued int64
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("topic = ?", rabbitmq.EvtOrderManagementCancelled).Count(&queued).Error)

	_, err := repo.RequestCancel(context.Background(), uuid.NewString(), t0, requestCancelEvent)

	require.ErrorIs(t, err, domain.ErrNotFound)
	var after int64
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("topic = ?", rabbitmq.EvtOrderManagementCancelled).Count(&after).Error)
	assert.Equal(t, queued, after)
}

// The first cancel is held inside its transaction, after it moved the order and under its row lock;
// the second starts only then and waits for the lock, so it reads the order as the first left it.
// Without the lock it would read the order completed and answer cancelled a second time.
func TestRequestCancel_ASecondCancelWaitsForTheFirstAndAnswersAlreadyCancelled(t *testing.T) {
	db := setupDB(t)
	repo, order := completedOrder(t, db)
	held, release := make(chan struct{}), make(chan struct{})
	results := make(chan string, 2)
	go func() {
		r, err := repo.RequestCancel(context.Background(), order.ID, t0, func(o domain.ProductOrder, result string) domain.OutboxEvent {
			close(held)
			<-release
			return requestCancelEvent(o, result)
		})
		assert.NoError(t, err)
		results <- r
	}()
	<-held
	go func() {
		r, err := repo.RequestCancel(context.Background(), order.ID, t0, requestCancelEvent)
		assert.NoError(t, err)
		results <- r
	}()
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, db.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting).Error)
		return waiting == 1
	}, 10*time.Second, 5*time.Millisecond, "the second cancel waits for the first one's lock")
	close(release)

	first, second := <-results, <-results
	assert.Equal(t, []string{"cancelled", "already_cancelled"}, []string{first, second})
	assert.Equal(t, []string{"cancelled", "already_cancelled"}, answers(t, db, order.SagaID))
}

func TestRequestCancel_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"lookup", "query", "product_orders"},
		{"update", "update", "product_orders"},
		{"outbox insert", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo, order := completedOrder(t, db)
			failWhen(t, db, tc.kind, tc.needle)

			_, err := repo.RequestCancel(context.Background(), order.ID, t0, requestCancelEvent)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db request cancel failed")
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			var state string
			require.NoError(t, clean.Raw(`SELECT state FROM product_orders WHERE id = ?`, order.ID).Scan(&state).Error)
			assert.Equal(t, domain.StateCompleted, state)
			assert.Empty(t, answers(t, clean, order.SagaID))
		})
	}
}

func installCmd(order domain.ProductOrder, wo string, at time.Time) domain.InstallationCommand {
	return domain.InstallationCommand{WorkOrderID: wo, AppointmentID: uuid.NewString(), OrderID: order.ID, State: "completed", CompletedAt: at}
}

func installed(o domain.ProductOrder) domain.OutboxEvent {
	payload, _ := json.Marshal(map[string]string{"sagaId": o.SagaID, "orderId": o.ID, "state": o.State, "workOrderId": o.Installation.WorkOrderID})
	return domain.OutboxEvent{ID: uuid.NewString(), Topic: domain.EvtInstallationCompleted, Payload: payload, Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}
}

func installations(t *testing.T, db *gorm.DB, sagaID string) []repository.OutboxTable {
	t.Helper()
	var rows []repository.OutboxTable
	require.NoError(t, db.Where("topic = ? AND payload->>'sagaId' = ?", domain.EvtInstallationCompleted, sagaID).Order("created_at, id").Find(&rows).Error)
	return rows
}

func TestRecordInstallation_RecordsTheFirstVisitOnceAndNeverTouchesTheOrderState(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	_, err := repo.CompleteOrder(context.Background(), order.ID, t0, completedEvent(order.SagaID, order.ID))
	require.NoError(t, err)
	wo := uuid.NewString()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|u1")

	result, state, err := repo.RecordInstallation(ctx, installCmd(order, wo, t0.Add(time.Minute)), t0.Add(time.Hour), installed)
	require.NoError(t, err)
	assert.Equal(t, domain.InstallationApplied, result)
	assert.Equal(t, domain.StateCompleted, state)

	stored, err := repo.GetOrder(ctx, order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, stored.State, "the product order's own state is untouched")
	require.NotNil(t, stored.Installation)
	assert.Equal(t, domain.Installation{WorkOrderID: wo, CompletedAt: t0.Add(time.Minute)}, *stored.Installation)
	assert.Nil(t, stored.Fulfilment, "the fulfilment is a separate fact")
	rows := installations(t, db, order.SagaID)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{"user":"auth0|u1","X-User-ID":"auth0|u1"}`, string(rows[0].Headers))
	var auditUser string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'product_orders' AND action = 'U' AND new_data->>'installation_work_order_id' = ? AND new_data->>'id' = ?`, wo, order.ID).Scan(&auditUser).Error)
	assert.Equal(t, "auth0|u1", auditUser)
}

func TestRecordInstallation_ARedeliveryAndASecondVisitChangeAndQueueNothing(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	wo := uuid.NewString()
	record := func(id string) string {
		result, _, err := repo.RecordInstallation(context.Background(), installCmd(order, id, t0), t0, installed)
		require.NoError(t, err)
		return result
	}

	assert.Equal(t, domain.InstallationApplied, record(wo))
	assert.Equal(t, domain.InstallationDuplicate, record(wo), "a redelivery")
	assert.Equal(t, domain.InstallationOther, record(uuid.NewString()), "the first visit stands")

	stored, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, wo, stored.Installation.WorkOrderID)
	assert.Len(t, installations(t, db, order.SagaID), 1)
}

func TestRecordInstallation_AnUnknownOrderIsNotFoundAndAnOrderWithoutAVisitHasNone(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	stored, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Nil(t, stored.Installation)

	_, _, err = repo.RecordInstallation(context.Background(), domain.InstallationCommand{WorkOrderID: uuid.NewString(), OrderID: uuid.NewString(), State: "completed", CompletedAt: t0}, t0, installed)

	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestRecordInstallation_ConcurrentDeliveriesRecordOneVisit(t *testing.T) {
	db := setupDB(t)
	repo, order := storedOrder(t, db)
	wos := []string{uuid.NewString(), uuid.NewString()}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := repo.RecordInstallation(context.Background(), installCmd(order, wos[i%2], t0), t0, installed)
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	stored, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Contains(t, wos, stored.Installation.WorkOrderID)
	assert.Len(t, installations(t, db, order.SagaID), 1, "one notification, for the visit that stands")
}

func TestRecordInstallation_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"lock", "query", "product_orders"},
		{"update", "update", "product_orders"},
		{"outbox insert", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo, order := storedOrder(t, db)
			failWhen(t, db, tc.kind, tc.needle)

			_, _, err := repo.RecordInstallation(context.Background(), installCmd(order, uuid.NewString(), t0), t0, installed)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db record installation failed")
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := clean.DB()
			require.NoError(t, err)
			defer func() { _ = sqlDB.Close() }()
			assert.Empty(t, installations(t, clean, order.SagaID))
			var wo *string
			require.NoError(t, clean.Raw(`SELECT installation_work_order_id FROM product_orders WHERE id = ?`, order.ID).Scan(&wo).Error)
			assert.Nil(t, wo)
		})
	}
}

// The installation columns are set together or not at all.
func TestInstallationColumns_AreConstrained(t *testing.T) {
	db := setupDB(t)
	_, order := storedOrder(t, db)

	partial := db.Exec(`UPDATE product_orders SET installation_work_order_id = ? WHERE id = ?`, uuid.NewString(), order.ID).Error
	assert.ErrorContains(t, partial, "product_orders_installation_all_or_none")
}
