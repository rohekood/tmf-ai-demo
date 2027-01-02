package usecase_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

const (
	retryTicket  = "8f14e45f-ceea-467a-9575-1d1f4b2a2b11"
	retryTicket2 = "e4da3b7f-bbce-4345-9777-2b0f0e0a1c22"
)

// failedOrder stores an order of the product order "ord-1" that failed: its first resource order
// was refused, so it is final.
func failedOrder(t *testing.T) (svcSet, domain.Order) {
	t.Helper()
	svc, repo, pub, o := started(t, 2)
	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestFailed, "no port")))
	require.Equal(t, domain.StateFailed, repo.orders[o.ID].State)
	pub.events, pub.commands = nil, nil
	return svcSet{svc, repo, pub}, repo.orders[o.ID]
}

type svcSet struct {
	svc  *usecase.Service
	repo *fakeRepo
	pub  *fakePub
}

func retryOf(repo *fakeRepo, ticket string) (domain.Order, bool) {
	for _, o := range repo.orders {
		if o.ExternalID == "ord-1:retry:"+ticket {
			return o, true
		}
	}
	return domain.Order{}, false
}

func TestRetryFailedOrder_PlacesANewOrderWithTheItemsOfTheFailedOne(t *testing.T) {
	s, failed := failedOrder(t)

	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))

	retry, ok := retryOf(s.repo, retryTicket)
	require.True(t, ok, "a service order under <orderId>:retry:<ticketId>")
	assert.NotEqual(t, failed.ID, retry.ID)
	assert.Equal(t, "ord-1", retry.OrderID, "Order Management reads orderId")
	require.Len(t, retry.Items, len(failed.Items))
	for i, it := range retry.Items {
		assert.Equal(t, failed.Items[i].ID, it.ID)
		assert.Equal(t, failed.Items[i].SpecificationID, it.SpecificationID)
	}
	assert.Equal(t, domain.StateInProgress, retry.State, "fulfilment starts at once, like any new order")
	assert.Equal(t, domain.StateFailed, s.repo.orders[failed.ID].State, "the failed order stays as it is")
	require.NotEmpty(t, s.pub.events)
	assert.Equal(t, "ord-1:retry:"+retryTicket, s.pub.events[0].order.ExternalID)
	assert.Equal(t, "ord-1", s.pub.events[0].order.OrderID)
}

func TestRetryFailedOrder_IsIdempotentPerTicket(t *testing.T) {
	s, failed := failedOrder(t)
	cmd := domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}
	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), cmd))
	orders, events, commands := len(s.repo.orders), len(s.pub.events), len(s.pub.commands)

	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), cmd))

	assert.Len(t, s.repo.orders, orders, "a redelivery stores nothing")
	assert.Len(t, s.pub.events, events)
	assert.Len(t, s.pub.commands, commands)
}

func TestRetryFailedOrder_AnotherTicketIsAnotherRetry(t *testing.T) {
	s, failed := failedOrder(t)
	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
	first, _ := retryOf(s.repo, retryTicket)
	first.State = domain.StateFailed // the first retry ended: another ticket may retry again
	s.repo.orders[first.ID] = first
	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket2, ServiceOrderID: failed.ID}))

	_, firstPlaced := retryOf(s.repo, retryTicket)
	_, secondPlaced := retryOf(s.repo, retryTicket2)
	assert.True(t, firstPlaced && secondPlaced)
}

// TMF641 / TMF638: a product order item is one service and the inventory holds its one current
// instance, so a second retry beside a live (or completed) order would create a second service.
func TestRetryFailedOrder_NotBesideALiveOrder(t *testing.T) {
	for _, state := range []string{domain.StateAcknowledged, domain.StateInProgress, domain.StateCompleted} {
		t.Run(state, func(t *testing.T) {
			s, failed := failedOrder(t)
			require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
			first, _ := retryOf(s.repo, retryTicket)
			first.State = state
			s.repo.orders[first.ID] = first
			orders, events := len(s.repo.orders), len(s.pub.events)

			require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket2, ServiceOrderID: failed.ID}))

			_, placed := retryOf(s.repo, retryTicket2)
			assert.False(t, placed)
			assert.Len(t, s.repo.orders, orders)
			assert.Len(t, s.pub.events, events)

			// the ticket that placed the live order is still idempotent
			require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
			assert.Len(t, s.repo.orders, orders)
		})
	}
}

func TestRetryFailedOrder_ARetryOfARetryKeepsTheProductOrderIDInTheExternalID(t *testing.T) {
	s, failed := failedOrder(t)
	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
	first, _ := retryOf(s.repo, retryTicket)
	// The retry fails too: it needs the same state a failed order has.
	first.State = domain.StateFailed
	s.repo.orders[first.ID] = first

	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket2, ServiceOrderID: first.ID}))

	_, ok := retryOf(s.repo, retryTicket2)
	assert.True(t, ok, "<orderId>:retry:<ticket2>, not <orderId>:retry:<ticket1>:retry:<ticket2>")
}

func TestRetryFailedOrder_OnlyAFailedOrderIsRetried(t *testing.T) {
	for _, state := range []string{domain.StateInProgress, domain.StateCompleted, domain.StateCancelled} {
		t.Run(state, func(t *testing.T) {
			svc, repo, pub, o := started(t, 1)
			o.State = state
			repo.orders[o.ID] = o
			orders := len(repo.orders)

			require.NoError(t, svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: o.ID}))

			assert.Len(t, repo.orders, orders, "a ticket resolved for an order that did not fail changes nothing")
			assert.Empty(t, pub.events)
		})
	}
}

func TestRetryFailedOrder_ACancelledProductOrderIsNotRetried(t *testing.T) {
	s, failed := failedOrder(t)
	// The product order is cancelled after the service order failed: the cancel records it.
	require.NoError(t, s.svc.CancelForProductOrder(context.Background(), "ord-1"))
	orders := len(s.repo.orders)

	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))

	assert.Len(t, s.repo.orders, orders)
	assert.Contains(t, s.repo.lockedIDs, "ord-1", "the retry takes the product order's lock, so it takes turns with the cancel")
}

func TestRetryFailedOrder_UnknownOrderIsNotFound(t *testing.T) {
	svc, _, _, _ := setup()
	err := svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: "c4ca4238-a0b9-4382-8dcc-509a6f75849b"})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestRetryFailedOrder_InvalidCommand(t *testing.T) {
	svc, _, _, tm := setup()
	err := svc.RetryFailedOrder(context.Background(), domain.RetryCommand{})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	assert.Zero(t, tm.runs, "nothing is attempted")
}

func TestRetryFailedOrder_StorageFailuresAreReturnedSoTheEventIsRetried(t *testing.T) {
	cases := map[string]func(*fakeRepo){
		"read":    func(r *fakeRepo) { r.findErr = errBoom },
		"lock":    func(r *fakeRepo) { r.lockExtErr = errBoom },
		"list":    func(r *fakeRepo) { r.lsErr = errBoom },
		"cancels": func(r *fakeRepo) { r.cancelledErr = errBoom },
		"create":  func(r *fakeRepo) { r.createErr = errBoom },
	}
	for name, breakIt := range cases {
		t.Run(name, func(t *testing.T) {
			s, failed := failedOrder(t)
			breakIt(s.repo)
			err := s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID})
			assert.ErrorIs(t, err, errBoom)
		})
	}
}

func TestRetryFailedOrder_AnInvalidCopyIsPermanent(t *testing.T) {
	// A product order id so long that "<id>:retry:<ticket>" exceeds the externalId limit can never be placed.
	s, failed := failedOrder(t)
	long := failed
	long.OrderID = strings.Repeat("x", 120)
	s.repo.orders[failed.ID] = long

	err := s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
}

// TMF641 has no channel back to the resolver of a ticket: the serviceOrder's errorMessage and jeopardy
// belong to the order itself, and the dropped ticket has no order. The drop therefore stays silent
// towards the operator (the live retry carries the state, and its failure raises its own fallout
// ticket) and is logged at Warn with both orders, so support can tell why nothing was placed.
func TestRetryFailedOrder_ADroppedTicketIsLoggedWithTheLiveOrder(t *testing.T) {
	s, failed := failedOrder(t)
	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
	first, _ := retryOf(s.repo, retryTicket)
	buf := &strings.Builder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket2, ServiceOrderID: failed.ID}))

	log := buf.String()
	assert.Contains(t, log, "level=WARN")
	assert.Contains(t, log, "ticketId="+retryTicket2)
	assert.Contains(t, log, "liveServiceOrderId="+first.ID)
	assert.Contains(t, log, "failedServiceOrderId="+failed.ID)
}
