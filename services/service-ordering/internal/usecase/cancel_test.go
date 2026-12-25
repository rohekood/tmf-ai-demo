package usecase_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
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
	// The only answer of the order's only resource order completes or fails the order.
	for state, answered := range map[string]string{domain.StateCompleted: domain.RequestCompleted, domain.StateFailed: domain.RequestFailed} {
		t.Run(state, func(t *testing.T) {
			svc, repo, pub, o := started(t, 1)
			require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, answered, "")))
			require.Equal(t, state, repo.orders[o.ID].State)
			events, commands := len(pub.events), len(pub.commands)

			require.NoError(t, svc.CancelForProductOrder(context.Background(), "ord-1"))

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
