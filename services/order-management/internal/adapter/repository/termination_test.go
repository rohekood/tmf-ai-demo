package repository_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/repository"
	"tmf/services/order-management/internal/core/domain"
)

func terminationEvent(o domain.ProductOrder) domain.OutboxEvent {
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementTerminationRequested, Payload: []byte(`{"orderId":"` + o.ID + `"}`),
		Status: domain.OutboxStatusPending, CreatedAt: t0,
	}
}

// soldProduct stores the order that sold a product and records fulfilment state on it (empty: none),
// and returns the product as Product Inventory would describe it.
func soldProduct(t *testing.T, repo interface {
	CreateOrder(context.Context, domain.ProductOrder, func(domain.ProductOrder) domain.OutboxEvent) (domain.ProductOrder, error)
}, db *gorm.DB, fulfilment string) domain.OwnedProduct {
	t.Helper()
	order := newOrder(uuid.NewString(), t0)
	_, err := repo.CreateOrder(context.Background(), order, eventFor)
	require.NoError(t, err)
	switch fulfilment {
	case "":
		require.NoError(t, db.Exec(`UPDATE product_orders SET state = 'completed' WHERE id = ?`, order.ID).Error)
	case "cancelled-order":
		require.NoError(t, db.Exec(`UPDATE product_orders SET state = 'cancelled' WHERE id = ?`, order.ID).Error)
	case "acknowledged-order":
	default:
		require.NoError(t, db.Exec(`UPDATE product_orders SET state = 'completed', fulfilment_service_order_id = ?, fulfilment_state = ?, fulfilment_at = now() WHERE id = ?`,
			uuid.NewString(), fulfilment, order.ID).Error)
	}
	return domain.OwnedProduct{ID: uuid.NewString(), CustomerID: "cust-1", OfferingID: "o1", Status: "created", OrderID: order.ID, OrderItemID: "1"}
}

func terminationOrder(products ...domain.OwnedProduct) domain.ProductOrder {
	return domain.NewTerminationOrder(domain.Termination{CustomerID: "cust-1", Products: products}, t0)
}

func countOf(t *testing.T, db *gorm.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

func TestCreateTermination_StoresTheOrderTheClaimsAndTheEventTogether(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	p1, p2 := soldProduct(t, repo, db, "completed"), soldProduct(t, repo, db, "failed")
	order := terminationOrder(p1, p2)

	require.NoError(t, repo.CreateTermination(context.Background(), order, []domain.OwnedProduct{p1, p2}, terminationEvent))

	got, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.KindTermination, got.Kind)
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Equal(t, []string{p1.ID, p2.ID}, domain.TerminationIDs(got))
	assert.Equal(t, 2, countOf(t, db, `SELECT count(*) FROM product_terminations WHERE order_id = ?`, order.ID))
	assert.Equal(t, 1, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE topic = ? AND payload->>'orderId' = ?`,
		rabbitmq.EvtOrderManagementTerminationRequested, order.ID))
	assert.Equal(t, 2, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'product_terminations' AND new_data->>'order_id' = ?`, order.ID),
		"each claim is audited")
}

func TestCreateTermination_ACancelledOrdersProductCanBeEnded(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	p := soldProduct(t, repo, db, "cancelled-order")
	require.NoError(t, repo.CreateTermination(context.Background(), terminationOrder(p), []domain.OwnedProduct{p}, terminationEvent))
}

// A sale whose service order has nothing to fulfil (no resource item: still acknowledged; no
// service item: reported completed) is reported as such by the event, and the product can be ended
// while the sale's fulfilment is not final; once an operator takes the order (inProgress) it cannot.
func TestCreateTermination_ASaleWithNothingToFulfilCanBeEnded(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	for _, state := range []string{"acknowledged", "completed"} {
		p := soldProduct(t, repo, db, "")
		cmd := domain.FulfilmentCommand{ServiceOrderID: uuid.NewString(), OrderID: p.OrderID, State: state, NothingToFulfil: true, At: t0}
		_, err := repo.RecordFulfilment(context.Background(), cmd, t0, fulfilChanged)
		require.NoError(t, err)

		require.NoError(t, repo.CreateTermination(context.Background(), terminationOrder(p), []domain.OwnedProduct{p}, terminationEvent), state)
	}

	p := soldProduct(t, repo, db, "")
	so := uuid.NewString()
	for i, state := range []string{"acknowledged", "inProgress"} {
		_, err := repo.RecordFulfilment(context.Background(), domain.FulfilmentCommand{ServiceOrderID: so, OrderID: p.OrderID, State: state, NothingToFulfil: i == 0, At: t0.Add(time.Duration(i) * time.Minute)}, t0, fulfilChanged)
		require.NoError(t, err)
	}
	err := repo.CreateTermination(context.Background(), terminationOrder(p), []domain.OwnedProduct{p}, terminationEvent)
	assert.ErrorIs(t, err, domain.ErrNotTerminable)
}

// A termination order that decomposes to no service item (the offering has no termination rule) is
// reported completed with nothingToFulfil by Order Decomposition, under the termination order's id:
// the fulfilment is recorded on the termination order itself, flag included.
func TestRecordFulfilment_ATerminationWithNothingToTakeDownIsCompletedWithTheFlag(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	p := soldProduct(t, repo, db, "completed")
	order := terminationOrder(p)
	require.NoError(t, repo.CreateTermination(context.Background(), order, []domain.OwnedProduct{p}, terminationEvent))

	so := uuid.NewString()
	cmd := domain.FulfilmentCommand{ServiceOrderID: so, OrderID: order.ID, State: "completed", NothingToFulfil: true, At: t0.Add(time.Minute)}
	result, err := repo.RecordFulfilment(context.Background(), cmd, t0.Add(time.Hour), fulfilChanged)
	require.NoError(t, err)
	assert.Equal(t, domain.FulfilmentApplied, result)

	got, err := repo.GetOrder(context.Background(), order.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.KindTermination, got.Kind)
	assert.Equal(t, domain.Fulfilment{ServiceOrderID: so, State: "completed", NothingToFulfil: true, At: t0.Add(time.Minute)}, *got.Fulfilment)
}

func TestCreateTermination_Refusals(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	taken := soldProduct(t, repo, db, "completed")
	first := terminationOrder(taken)
	require.NoError(t, repo.CreateTermination(context.Background(), first, []domain.OwnedProduct{taken}, terminationEvent))
	unknown := domain.OwnedProduct{ID: uuid.NewString(), CustomerID: "cust-1", OrderID: uuid.NewString(), OrderItemID: "1"}

	for name, p := range map[string]domain.OwnedProduct{
		"no fulfilment yet":      soldProduct(t, repo, db, ""),
		"fulfilment in progress": soldProduct(t, repo, db, "inProgress"),
		"order not completed":    soldProduct(t, repo, db, "acknowledged-order"),
		"unknown order":          unknown,
		"already being ended":    taken,
	} {
		order := terminationOrder(p)
		err := repo.CreateTermination(context.Background(), order, []domain.OwnedProduct{p}, terminationEvent)

		require.ErrorIs(t, err, domain.ErrNotTerminable, name)
		_, getErr := repo.GetOrder(context.Background(), order.ID)
		assert.ErrorIs(t, getErr, domain.ErrNotFound, "%s: nothing is stored", name)
		assert.Equal(t, 0, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE payload->>'orderId' = ?`, order.ID), name)
	}
	assert.Equal(t, 1, countOf(t, db, `SELECT count(*) FROM product_terminations WHERE product_id = ?`, taken.ID))
}

func TestCreateTermination_FailureLeavesNothingBehind(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"order insert", "create", "product_orders"},
		{"original lookup", "query", "product_orders"},
		{"claim insert", "create", "product_terminations"},
		{"outbox insert", "create", "outbox_events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db)
			p := soldProduct(t, repo, db, "completed")
			order := terminationOrder(p)
			failWhen(t, db, tc.kind, tc.needle)

			err := repo.CreateTermination(context.Background(), order, []domain.OwnedProduct{p}, terminationEvent)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db create termination failed")
			clean, err := gorm.Open(gormPostgres.Open(strings.TrimSpace(dbURL)), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, _ := clean.DB()
			defer func() { _ = sqlDB.Close() }()
			assert.Equal(t, 0, countOf(t, clean, `SELECT count(*) FROM product_orders WHERE id = ?`, order.ID))
			assert.Equal(t, 0, countOf(t, clean, `SELECT count(*) FROM product_terminations WHERE product_id = ?`, p.ID))
		})
	}
}
