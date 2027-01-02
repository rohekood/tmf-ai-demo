package usecase

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// fakeOrders answers CompletedOrder from orders (by order id) and fails for the ids in failing.
type fakeOrders struct {
	orders  map[string]domain.OrderCompletedEvent
	missing map[string]bool
	failing map[string]bool
	asked   []string
	// tx is the fake transaction manager's flag; inTx records it on every call, so a test can prove
	// that Order Management is never asked under the account lock (inside the run transaction).
	tx   *bool
	inTx []bool
}

func (f *fakeOrders) CompletedOrder(_ context.Context, id string) (domain.OrderCompletedEvent, bool, error) {
	f.asked = append(f.asked, id)
	if f.tx != nil {
		f.inTx = append(f.inTx, *f.tx)
	}
	if f.failing[id] {
		return domain.OrderCompletedEvent{}, false, errors.New("order management down")
	}
	e, ok := f.orders[id]
	return e, ok && !f.missing[id], nil
}

func oldOrderCharge(order string) domain.RatedCharge {
	c := charge()
	c.OrderID = order
	return c
}

func backfillService(orders *fakeOrders, repo *fakeRepo, charges ...domain.RatedCharge) *Service {
	s := newService(&fakeSource{charges: charges}, repo)
	orders.tx = s.tm.(fakeTM).inTx
	return s.WithOrderSource(orders)
}

func logs(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestBackfill_AnOrderWithoutARecordedSagaIsRecordedFromOrderManagementAndBilled(t *testing.T) {
	buf := logs(t)
	repo := &fakeRepo{sagas: map[string]string{}}
	orders := &fakeOrders{orders: map[string]domain.OrderCompletedEvent{"o1": {SagaID: "saga-1", OrderID: "o1", CustomerID: "c1"}}}
	// The fake repository does not store: it answers the saga the way the real one would after RecordOrder.
	repo.afterRecord = func() { repo.sagas = map[string]string{"o1": "saga-1"} }

	res, err := backfillService(orders, repo, oldOrderCharge("o1")).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, [][3]string{{"c1", "o1", "saga-1"}}, repo.orders)
	assert.Equal(t, domain.RunCreated, res.State)
	assert.Empty(t, res.Held)
	assert.Contains(t, buf.String(), "order saga backfilled")
}

func TestBackfill_NoRequestToOrderManagementIsMadeInsideTheRunTransaction(t *testing.T) {
	repo := &fakeRepo{sagas: map[string]string{}}
	orders := &fakeOrders{orders: map[string]domain.OrderCompletedEvent{
		"o1": {SagaID: "s1", OrderID: "o1", CustomerID: "c1"}, "o2": {SagaID: "s2", OrderID: "o2", CustomerID: "c1"}}}

	_, err := backfillService(orders, repo, oldOrderCharge("o1"), oldOrderCharge("o2")).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, []bool{false, false}, orders.inTx, "every lookup ran before the transaction, not under the account lock")
}

func TestBackfill_OnlyTheUnrecordedOrdersOfUnbilledRecurringChargesAreLookedUpOnce(t *testing.T) {
	repo := &fakeRepo{sagas: map[string]string{"known": "saga-k"}}
	orders := &fakeOrders{orders: map[string]domain.OrderCompletedEvent{"o2": {SagaID: "s2", OrderID: "o2", CustomerID: "c1"}}}
	oneTime := oldOrderCharge("ot")
	oneTime.Type = domain.TypeOneTime
	billed := oldOrderCharge("b")
	billed.IsBilled = true
	noOrder := oldOrderCharge("")

	_, err := backfillService(orders, repo, oldOrderCharge("known"), oldOrderCharge("o2"), oldOrderCharge("o2"), oneTime, billed, noOrder).
		RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, []string{"o2"}, orders.asked)
	assert.Equal(t, [][3]string{{"c1", "o2", "s2"}}, repo.orders)
}

func TestBackfill_NothingToLookUpMakesNoRequest(t *testing.T) {
	orders := &fakeOrders{}
	repo := &fakeRepo{}

	_, err := backfillService(orders, repo, oldOrderCharge("o1")).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Empty(t, orders.asked)
	assert.Empty(t, repo.orders)
}

func TestBackfill_NoRecurringUnbilledChargeMakesNoLookup(t *testing.T) {
	orders := &fakeOrders{}
	oneTime := oldOrderCharge("o9")
	oneTime.Type = domain.TypeOneTime

	_, err := backfillService(orders, &fakeRepo{}, oneTime).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Empty(t, orders.asked)
}

func TestBackfill_WithoutAnOrderSourceTheOrderStaysHeld(t *testing.T) {
	repo := &fakeRepo{sagas: map[string]string{}}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, res.Held, 1)
	assert.Equal(t, domain.HeldOrderNotRecorded, res.Held[0].Reason)
	assert.Empty(t, repo.orders)
}

func TestBackfill_AnOrderThatCannotBeUsedStaysHeldAndNeverFailsTheRun(t *testing.T) {
	good := domain.OrderCompletedEvent{SagaID: "s", OrderID: "o1", CustomerID: "c1"}
	cases := map[string]struct {
		orders *fakeOrders
		repo   *fakeRepo
		log    string
	}{
		"order management fails": {&fakeOrders{failing: map[string]bool{"o1": true}}, &fakeRepo{sagas: map[string]string{}}, "order not read from order management"},
		"not completed or unknown": {&fakeOrders{orders: map[string]domain.OrderCompletedEvent{"o1": good}, missing: map[string]bool{"o1": true}},
			&fakeRepo{sagas: map[string]string{}}, "unknown or not completed"},
		"another customer's order": {&fakeOrders{orders: map[string]domain.OrderCompletedEvent{"o1": {SagaID: "s", OrderID: "o1", CustomerID: "other"}}},
			&fakeRepo{sagas: map[string]string{}}, "not a completed order of this account"},
		"no saga": {&fakeOrders{orders: map[string]domain.OrderCompletedEvent{"o1": {OrderID: "o1", CustomerID: "c1"}}},
			&fakeRepo{sagas: map[string]string{}}, "not a completed order of this account"},
		"another order id": {&fakeOrders{orders: map[string]domain.OrderCompletedEvent{"o1": {SagaID: "s", OrderID: "zz", CustomerID: "c1"}}},
			&fakeRepo{sagas: map[string]string{}}, "not a completed order of this account"},
		"recording fails": {&fakeOrders{orders: map[string]domain.OrderCompletedEvent{"o1": good}}, &fakeRepo{sagas: map[string]string{}, fail: "record-order"}, "order saga not recorded"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			buf := logs(t)

			res, err := backfillService(tc.orders, tc.repo, oldOrderCharge("o1")).RunBill(context.Background(), "c1", "")

			require.NoError(t, err)
			assert.Equal(t, domain.RunNothingToBill, res.State)
			require.Len(t, res.Held, 1)
			assert.Equal(t, domain.HeldOrderNotRecorded, res.Held[0].Reason)
			assert.Contains(t, buf.String(), tc.log)
		})
	}
}

func TestBackfill_ReadingTheRecordedSagasFailingSkipsTheBackfillOnly(t *testing.T) {
	buf := logs(t)
	orders := &fakeOrders{}
	repo := &fakeRepo{fail: "sagas"}

	_, err := backfillService(orders, repo, oldOrderCharge("o1")).RunBill(context.Background(), "c1", "")

	assert.Error(t, err, "the run itself reads the sagas again and fails")
	assert.Empty(t, orders.asked)
	assert.Contains(t, buf.String(), "orders are not backfilled")
}

func TestBackfill_OneRunLooksUpAtMostMaxBackfillOrders(t *testing.T) {
	buf := logs(t)
	var charges []domain.RatedCharge
	for i := 0; i < maxBackfill+3; i++ {
		charges = append(charges, oldOrderCharge(fmt.Sprintf("old-%d", i)))
	}
	orders := &fakeOrders{}

	_, err := backfillService(orders, &fakeRepo{sagas: map[string]string{}}, charges...).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Len(t, orders.asked, maxBackfill)
	assert.Contains(t, buf.String(), "the rest wait for the next runs")
}

func TestBackfill_OrdersThatNeverResolveDoNotStarveTheOnesAfterThem(t *testing.T) {
	var charges []domain.RatedCharge
	for i := 0; i < maxBackfill+5; i++ {
		charges = append(charges, oldOrderCharge(fmt.Sprintf("o-%02d", i)))
	}
	late := fmt.Sprintf("o-%02d", maxBackfill+3)
	orders := &fakeOrders{orders: map[string]domain.OrderCompletedEvent{late: {SagaID: "s", OrderID: late, CustomerID: "c1"}}}
	repo := &fakeRepo{sagas: map[string]string{}}
	svc := backfillService(orders, repo, charges...)

	_, err := svc.RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	assert.Empty(t, repo.orders, "the first run looked at the first twenty only")
	orders.asked = nil
	_, err = svc.RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Len(t, orders.asked, maxBackfill)
	assert.Equal(t, "o-20", orders.asked[0], "the second run starts where the first stopped")
	assert.Equal(t, "o-00", orders.asked[5], "and wraps to the first")
	assert.Equal(t, [][3]string{{"c1", late, "s"}}, repo.orders, "the late good order is recorded by the second run")
}

func TestBackfill_TheRotationEndsWhenTheOrdersFitOneRun(t *testing.T) {
	var charges []domain.RatedCharge
	for i := 0; i < maxBackfill+1; i++ {
		charges = append(charges, oldOrderCharge(fmt.Sprintf("o-%02d", i)))
	}
	orders := &fakeOrders{}
	svc := backfillService(orders, &fakeRepo{sagas: map[string]string{}}, charges...)
	_, err := svc.RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	require.NotEmpty(t, svc.backfillAt)

	svc.src = &fakeSource{charges: charges[:3]}
	orders.asked = nil
	_, err = svc.RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, []string{"o-00", "o-01", "o-02"}, orders.asked)
	assert.Empty(t, svc.backfillAt)
}

func TestBackfill_TheCursorIsDroppedWhenNoOrderIsLeftToLookUp(t *testing.T) {
	var charges []domain.RatedCharge
	for i := 0; i < maxBackfill+1; i++ {
		charges = append(charges, oldOrderCharge(fmt.Sprintf("o-%02d", i)))
	}
	orders := &fakeOrders{}
	svc := backfillService(orders, &fakeRepo{sagas: map[string]string{}}, charges...)
	_, err := svc.RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	require.NotEmpty(t, svc.backfillAt)

	svc.src = &fakeSource{}
	_, err = svc.RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Empty(t, svc.backfillAt)
}

func TestBackfill_TheCursorSurvivesOrdersBeingRecordedBetweenRuns(t *testing.T) {
	var charges []domain.RatedCharge
	for i := 0; i < 45; i++ {
		charges = append(charges, oldOrderCharge(fmt.Sprintf("o-%02d", i)))
	}
	orders := &fakeOrders{}
	repo := &fakeRepo{sagas: map[string]string{}}
	svc := backfillService(orders, repo, charges...)
	visited := map[string]bool{}
	run := func() {
		orders.asked = nil
		_, err := svc.RunBill(context.Background(), "c1", "")
		require.NoError(t, err)
		for _, id := range orders.asked {
			visited[id] = true
		}
	}

	run()
	require.Equal(t, "o-00", orders.asked[0])
	require.Equal(t, "o-19", orders.asked[maxBackfill-1])
	for i := 0; i < 10; i++ { // the event records the first ten, so the pending list shrinks
		repo.sagas[fmt.Sprintf("o-%02d", i)] = "s"
	}
	run()

	assert.Equal(t, "o-20", orders.asked[0], "the second run goes on after the last order looked up, not at an index of the shorter list")
	assert.Equal(t, "o-39", orders.asked[maxBackfill-1])
	run()
	for i := 10; i < 45; i++ {
		assert.True(t, visited[fmt.Sprintf("o-%02d", i)], "o-%02d is visited within ceil(n/batch) runs", i)
	}
}

func TestBackfill_TheCursorSurvivesARunWhoseSagasCannotBeRead(t *testing.T) {
	var charges []domain.RatedCharge
	for i := 0; i < maxBackfill+1; i++ {
		charges = append(charges, oldOrderCharge(fmt.Sprintf("o-%02d", i)))
	}
	buf := logs(t)
	orders := &fakeOrders{}
	svc := backfillService(orders, &fakeRepo{sagas: map[string]string{}}, charges...)
	_, err := svc.RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	require.NotEmpty(t, svc.backfillAt)
	before := map[string]string{}
	for k, v := range svc.backfillAt {
		before[k] = v
	}

	svc.repo = &fakeRepo{fail: "sagas"}
	_, err = svc.RunBill(context.Background(), "c1", "")

	assert.Error(t, err, "the run itself reads the sagas again and fails")
	assert.Contains(t, buf.String(), "orders are not backfilled")
	assert.Equal(t, before, svc.backfillAt, "a failed read neither advances nor drops the cursor")
}
