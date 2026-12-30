package usecase_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

func TestCancelForProductOrder_CancelsTheOrderAndReleasesItsResources(t *testing.T) {
	svc, repo, pub, o := started(t, 2)
	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestCompleted, "")))

	require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))

	got := repo.orders[o.ID]
	assert.Equal(t, domain.StateCancelled, got.State)
	assert.Equal(t, domain.CancellationReasonProductOrder, got.CancellationReason)
	assert.Equal(t, []string{domain.RequestReleased, domain.RequestReleased}, states(repo))
	require.Len(t, cancels(pub), 2, "a completed and a requested resource order are both given back")
	assert.Equal(t, domain.CancellationReasonProductOrder, cancels(pub)[0].reason)
	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.StateCancelled, pub.events[0].order.State)
	assert.Equal(t, domain.StateInProgress, pub.events[0].previous)
	assert.Contains(t, repo.locked, true, "under the order's row lock")
}

func TestCancelForProductOrder_AcknowledgedOrderWithoutResourcesIsCancelled(t *testing.T) {
	svc, repo, pub, _ := setup()
	o, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)
	pub.events = nil

	require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))

	assert.Equal(t, domain.StateCancelled, repo.orders[o.ID].State)
	assert.Len(t, pub.events, 1)
	assert.Empty(t, pub.commands)
}

func TestCancelForProductOrder_ARedeliveryChangesNothing(t *testing.T) {
	svc, repo, pub, o := started(t, 1)
	require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))
	events, commands := len(pub.events), len(pub.commands)

	require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))

	assert.Equal(t, domain.StateCancelled, repo.orders[o.ID].State)
	assert.Len(t, pub.events, events)
	assert.Len(t, pub.commands, commands)
}

func TestCancelForProductOrder_AFinalOrderStaysAsItIs(t *testing.T) {
	// The activation passes (completed) or the only resource order fails (failed).
	for _, state := range []string{domain.StateCompleted, domain.StateFailed} {
		t.Run(state, func(t *testing.T) {
			svc, repo, pub, o := started(t, 1)
			if state == domain.StateCompleted {
				activated(t, svc, repo, o.ID)
			} else {
				require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestFailed, "")))
			}
			require.Equal(t, state, repo.orders[o.ID].State)
			events, commands := len(pub.events), len(pub.commands)

			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))
			slog.SetDefault(old)

			var rec map[string]any
			require.NoError(t, json.Unmarshal(buf.Bytes(), &rec), buf.String())
			assert.Equal(t, "WARN", rec["level"], "an operator must be able to find the inconsistency")
			assert.Equal(t, usecase.CancelledButFinalMessage, rec["msg"])
			assert.Equal(t, "ord-1", rec["orderId"])
			assert.Equal(t, o.ID, rec["serviceOrderId"])
			assert.Equal(t, state, rec["state"])

			assert.Equal(t, state, repo.orders[o.ID].State)
			assert.Len(t, pub.events, events, "nothing announced")
			assert.Len(t, pub.commands, commands, "nothing released")
		})
	}
}

func TestCancelForProductOrder_AnUnknownProductOrderIsIgnored(t *testing.T) {
	svc, repo, pub, o := started(t, 1)

	require.NoError(t, svc.CancelForProductOrder(context.Background(), "somebody-elses"))

	assert.Equal(t, domain.StateInProgress, repo.orders[o.ID].State)
	assert.Empty(t, pub.events)
	assert.Empty(t, pub.commands)
}

var errBoom = errors.New("boom")

func TestCancelForProductOrder_Failures(t *testing.T) {
	svc, repo, _, _ := started(t, 1)
	for _, id := range []string{"", strings.Repeat("x", 300)} {
		err := svc.CancelForProductOrder(context.Background(), id)
		assert.ErrorIs(t, err, domain.ErrInvalidRequest, "an id that names no order can never be processed")
	}

	repo.findErr = errBoom
	assert.ErrorIs(t, svc.CancelForProductOrder(context.Background(), "ord-1"), errBoom, "a storage failure is returned, so the event is retried")
}

func TestCancelForProductOrder_AFinalOrderThatCannotBeReadForTheLogIsRetried(t *testing.T) {
	svc, repo, _, o := started(t, 1)
	activated(t, svc, repo, o.ID)
	repo.findCalls, repo.findErrFrom = 0, 2 // the cancel's own read works, the one for the log fails

	assert.ErrorIs(t, svc.CancelForProductOrder(context.Background(), "ord-1"), errBoom)
}

func TestCancelForProductOrder_ACancelBeforeTheServiceOrderExistsIsRecordedNotLost(t *testing.T) {
	svc, repo, pub, _ := setup()

	require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))

	assert.Equal(t, map[string]time.Time{"ord-1": t0}, repo.cancelled, "recorded with the clock's time")
	assert.Equal(t, []string{"ord-1"}, repo.lockedIDs, "under the external id's lock")
	assert.Empty(t, repo.orders)
	assert.Empty(t, pub.events)
}

func TestCreateOrder_AfterTheRecordedCancelStoresTheOrderCancelledWithoutAskingForResources(t *testing.T) {
	for _, allocate := range []bool{false, true} {
		repo, pub := newRepo(), &fakePub{}
		svc := usecase.New(repo, &fakeTM{}, pub, usecase.WithClock(func() time.Time { return t0.Add(time.Hour) }), usecase.WithResourceAllocation(allocate))
		require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))

		o, created, err := svc.CreateOrder(context.Background(), request())

		require.NoError(t, err)
		assert.True(t, created)
		assert.Equal(t, domain.StateCancelled, o.State)
		assert.Equal(t, domain.CancellationReasonProductOrder, o.CancellationReason)
		require.NotNil(t, o.CancelledAt)
		assert.Equal(t, repo.orders[o.ID], o, "the stored order is the cancelled one")
		for _, it := range repo.orders[o.ID].Items {
			assert.Equal(t, domain.StateCancelled, it.State)
		}
		require.Len(t, pub.events, 2, "announced acknowledged, then cancelled")
		assert.Equal(t, domain.StateAcknowledged, pub.events[0].order.State)
		assert.Equal(t, domain.StateCancelled, pub.events[1].order.State)
		assert.Equal(t, domain.StateAcknowledged, pub.events[1].previous)
		assert.Empty(t, pub.commands, "no resource order was asked for, so none is released")
		assert.Empty(t, repo.requests)
		assert.Equal(t, []string{"ord-1", "ord-1"}, repo.lockedIDs, "the cancel and the create both take the lock")

		again, created, err := svc.CreateOrder(context.Background(), request())
		require.NoError(t, err)
		assert.False(t, created, "a redelivered create finds the cancelled order")
		assert.Equal(t, domain.StateCancelled, again.State)
		assert.Len(t, pub.events, 2)
	}
}

func TestCreateOrder_ForAnotherProductOrderIsUnaffectedByARecordedCancel(t *testing.T) {
	svc, repo, _, _ := setup()
	require.NoError(t, svc.CancelForProductOrder(context.Background(), "other"))

	o, _, err := svc.CreateOrder(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateAcknowledged, repo.orders[o.ID].State)
}

func TestCancelAndCreate_FailuresAreReturnedAndTheEventIsRetried(t *testing.T) {
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"the lock":             func(r *fakeRepo, _ *fakePub) { r.lockExtErr = errBoom },
		"recording the cancel": func(r *fakeRepo, _ *fakePub) { r.recordErr = errBoom },
	} {
		t.Run("cancel: "+name, func(t *testing.T) {
			svc, repo, pub, _ := setup()
			arrange(repo, pub)
			assert.ErrorIs(t, svc.CancelForProductOrder(context.Background(), "ord-1"), errBoom)
		})
	}
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"the lock":                   func(r *fakeRepo, _ *fakePub) { r.lockExtErr = errBoom },
		"looking up the cancel":      func(r *fakeRepo, _ *fakePub) { r.cancelledErr = errBoom },
		"saving the cancelled order": func(r *fakeRepo, _ *fakePub) { r.saveErr = errBoom; r.cancelled = map[string]time.Time{"ord-1": t0} },
		"announcing the cancel": func(_ *fakeRepo, p *fakePub) {
			p.err, p.failEvent = errBoom, 2
		},
	} {
		t.Run("create: "+name, func(t *testing.T) {
			svc, repo, pub, _ := setup()
			repo.cancelled = map[string]time.Time{"ord-1": t0}
			arrange(repo, pub)
			_, _, err := svc.CreateOrder(context.Background(), request())
			assert.ErrorIs(t, err, errBoom)
		})
	}
}

func TestCancelForProductOrder_CancelsTheRetryOfAFailedOrderToo(t *testing.T) {
	s, failed := failedOrder(t)
	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
	retry, _ := retryOf(s.repo, retryTicket)
	require.Equal(t, domain.StateInProgress, retry.State)
	s.pub.events, s.pub.commands = nil, nil

	require.NoError(t, s.svc.CancelForProductOrder(context.Background(), "ord-1"))

	assert.Equal(t, domain.StateFailed, s.repo.orders[failed.ID].State, "the failed order is final")
	assert.Equal(t, domain.StateCancelled, s.repo.orders[retry.ID].State, "the retry is the product order's live fulfilment")
	assert.Equal(t, domain.CancellationReasonProductOrder, s.repo.orders[retry.ID].CancellationReason)
	assert.NotEmpty(t, cancels(s.pub), "its resources are given back")
	assert.Contains(t, s.repo.cancelled, "ord-1", "a retry placed later is not started for a cancelled product order")
}

func TestCancelForProductOrder_ARetryThatIsFinalStaysAsItIs(t *testing.T) {
	s, failed := failedOrder(t)
	require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
	retry, _ := retryOf(s.repo, retryTicket)
	retry.State = domain.StateCompleted
	s.repo.orders[retry.ID] = retry

	require.NoError(t, s.svc.CancelForProductOrder(context.Background(), "ord-1"))

	assert.Equal(t, domain.StateCompleted, s.repo.orders[retry.ID].State)
}

func TestCancelForProductOrder_RetryFailuresAreReturnedSoTheEventIsRetried(t *testing.T) {
	t.Run("list", func(t *testing.T) {
		s, _ := failedOrder(t)
		s.repo.lsErr = errBoom
		assert.ErrorIs(t, s.svc.CancelForProductOrder(context.Background(), "ord-1"), errBoom)
	})
	t.Run("record", func(t *testing.T) {
		s, _ := failedOrder(t)
		s.repo.recordErr = errBoom
		assert.ErrorIs(t, s.svc.CancelForProductOrder(context.Background(), "ord-1"), errBoom)
	})
	t.Run("transition", func(t *testing.T) {
		s, failed := failedOrder(t)
		require.NoError(t, s.svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
		s.pub.err = errBoom
		assert.ErrorIs(t, s.svc.CancelForProductOrder(context.Background(), "ord-1"), errBoom)
	})
}
