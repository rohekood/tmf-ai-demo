package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

// soldFibre is a service order of a fibre product that was fulfilled: its CFS and one GPON RFS,
// the RFS holding resources and configured on the network.
func soldFibre(t *testing.T) (*usecase.Service, *fakeRepo, *fakePub, domain.Order) {
	t.Helper()
	svc, repo, pub := allocating()
	o, _, err := svc.CreateOrder(context.Background(), broadband(1, false))
	require.NoError(t, err)
	activated(t, svc, repo, o.ID)
	require.Equal(t, domain.StateCompleted, repo.orders[o.ID].State)
	pub.events, pub.commands = nil, nil
	return svc, repo, pub, o
}

// terminationOf is the service order of delete items the decomposition makes of the end of the
// fibre product sold by order "ord-1".
func terminationOf() domain.OrderRequest {
	return domain.OrderRequest{ExternalID: "term-1", OrderID: "term-1", SagaID: "saga-t", CustomerID: "c1", Items: []domain.ItemRequest{
		{ID: "1.1", Action: domain.ActionDelete, SpecificationID: "CFS_HSI", SpecificationType: "CustomerFacingServiceSpecification",
			Terminates: &domain.Target{OrderID: "ord-1", ItemID: "i1.1"}},
		{ID: "1.2", Action: domain.ActionDelete, SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification",
			Terminates: &domain.Target{OrderID: "ord-1", ItemID: "i1.2"}},
	}}
}

func deactivations(pub *fakePub) []command {
	return commandsOf(pub, domain.CmdServiceDeactivationCreate)
}

func TestCreateOrder_ATerminationDeactivatesThenReleasesThenCompletes(t *testing.T) {
	svc, repo, pub, sold := soldFibre(t)
	ctx := context.Background()
	originalActivation := repo.activations[0].ExternalID
	originalRequest := repo.requests[0].ExternalID

	o, created, err := svc.CreateOrder(ctx, terminationOf())

	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, domain.StateInProgress, o.State)
	require.Len(t, deactivations(pub), 1, "only the RFS was configured on the network")
	d := deactivations(pub)[0].activation
	assert.Equal(t, domain.ResourceExternalID(o.ID, "1.2"), d.ExternalID)
	assert.Equal(t, originalActivation, d.TargetExternalID)
	assert.Equal(t, "RFS_GPON", d.SpecificationID)
	assert.Empty(t, cancels(pub), "the resources are given back only once the service is down")
	assert.Empty(t, creates(pub))
	require.Len(t, pub.events, 2, "acknowledged, then inProgress")
	assert.Equal(t, domain.StateInProgress, pub.events[1].order.State)
	assert.Equal(t, domain.ActionDelete, pub.events[1].order.Items[0].Action)
	assert.Equal(t, &domain.Target{OrderID: "ord-1", ItemID: "i1.1"}, pub.events[1].order.Items[0].Terminates)

	require.NoError(t, svc.ApplyActivationResult(ctx, domain.ActivationResult{ExternalID: d.ExternalID, State: domain.ActivationCompleted, Deactivation: true}))

	assert.Equal(t, domain.StateCompleted, repo.orders[o.ID].State)
	require.Len(t, cancels(pub), 1)
	assert.Equal(t, originalRequest, cancels(pub)[0].request.ExternalID)
	assert.Equal(t, usecase.ReasonProductTerminated, cancels(pub)[0].reason)
	assert.Equal(t, domain.RequestReleased, repo.requests[0].State)
	require.Len(t, pub.events, 3)
	assert.Equal(t, domain.StateCompleted, pub.events[2].order.State)
	assert.Equal(t, domain.StateCompleted, repo.orders[sold.ID].State, "the sold order is not touched")

	// A redelivery changes nothing more.
	require.NoError(t, svc.ApplyActivationResult(ctx, domain.ActivationResult{ExternalID: d.ExternalID, State: domain.ActivationCompleted, Deactivation: true}))
	assert.Len(t, cancels(pub), 1)
	assert.Len(t, pub.events, 3)
}

func TestApplyActivationResult_AFailedDeactivationFailsTheTerminationAndKeepsTheResources(t *testing.T) {
	svc, repo, pub, _ := soldFibre(t)
	ctx := context.Background()
	o, _, err := svc.CreateOrder(ctx, terminationOf())
	require.NoError(t, err)
	d := deactivations(pub)[0].activation

	require.NoError(t, svc.ApplyActivationResult(ctx, domain.ActivationResult{
		ExternalID: d.ExternalID, State: domain.ActivationFailed, Reason: "NMS unreachable", Deactivation: true}))

	got := repo.orders[o.ID]
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "service deactivation failed: NMS unreachable", got.Reason)
	assert.Empty(t, cancels(pub), "the service is still configured: its resources stay allocated")
	assert.Equal(t, domain.RequestCompleted, repo.requests[0].State)
}

func TestCreateOrder_ATerminationWithNothingConfiguredReleasesAndCompletesAtOnce(t *testing.T) {
	svc, repo, pub := allocating()
	ctx := context.Background()
	// The CFS alone: no resource order, no activation; it was completed over REST.
	sold := domain.OrderRequest{ExternalID: "ord-1", Items: []domain.ItemRequest{{ID: "i1.1", SpecificationID: "CFS_HSI"}}}
	so, _, err := svc.CreateOrder(ctx, sold)
	require.NoError(t, err)
	done := repo.orders[so.ID]
	_, _ = done.Transition(domain.StateInProgress, "", t0)
	_, _ = done.Transition(domain.StateCompleted, "", t0)
	repo.orders[so.ID] = done
	pub.events, pub.commands = nil, nil
	req := terminationOf()
	req.Items = req.Items[:1]

	o, _, err := svc.CreateOrder(ctx, req)

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, o.State)
	assert.Empty(t, deactivations(pub))
	assert.Empty(t, cancels(pub))
	require.Len(t, pub.events, 3, "acknowledged, inProgress, completed")
	assert.Equal(t, domain.StateCompleted, repo.orders[o.ID].State)
}

func TestCreateOrder_ATerminationOfAServiceOrderThatNeverRanHasNothingToUndo(t *testing.T) {
	for _, final := range []string{domain.StateFailed, domain.StateCancelled} {
		t.Run(final, func(t *testing.T) {
			svc, repo, pub, sold := soldFibre(t)
			o := repo.orders[sold.ID]
			o.State = final
			repo.orders[sold.ID] = o

			got, _, err := svc.CreateOrder(context.Background(), terminationOf())

			require.NoError(t, err)
			assert.Equal(t, domain.StateCompleted, got.State)
			assert.Empty(t, deactivations(pub))
			assert.Empty(t, cancels(pub))
		})
	}
}

func TestCreateOrder_ATerminationThatCannotBeCarriedOutFailsWithTheReason(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeRepo, domain.Order, *domain.OrderRequest)
		reason string
	}{
		"no service order of the product order": {func(_ *fakeRepo, _ domain.Order, r *domain.OrderRequest) {
			r.Items[0].Terminates.OrderID = "ord-unknown"
		}, "the service order of product order ord-unknown does not exist"},
		"the service order is still in progress": {func(repo *fakeRepo, sold domain.Order, _ *domain.OrderRequest) {
			o := repo.orders[sold.ID]
			o.State = domain.StateInProgress
			repo.orders[sold.ID] = o
		}, "the service order of product order ord-1 is inProgress, not at the end of its fulfilment"},
		"no such item": {func(_ *fakeRepo, _ domain.Order, r *domain.OrderRequest) {
			r.Items[0].Terminates.ItemID = "i9.9"
		}, "has no item i9.9 of specification CFS_HSI"},
		"another specification": {func(_ *fakeRepo, _ domain.Order, r *domain.OrderRequest) {
			r.Items[0].SpecificationID = "CFS_OTHER"
		}, "has no item i1.1 of specification CFS_OTHER"},
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo, pub, sold := soldFibre(t)
			req := terminationOf()
			tc.change(repo, sold, &req)

			o, _, err := svc.CreateOrder(context.Background(), req)

			require.NoError(t, err, "the command is processed: the order is the failure's record")
			assert.Equal(t, domain.StateFailed, o.State)
			assert.Contains(t, o.Reason, tc.reason)
			assert.Empty(t, deactivations(pub))
			assert.Empty(t, cancels(pub))
			require.Len(t, pub.events, 2, "acknowledged, then failed")
			assert.Equal(t, domain.StateAcknowledged, pub.events[1].previous)
		})
	}
}

func TestCreateOrder_ATerminationIsNotStartedWithoutFulfilment(t *testing.T) {
	svc, repo, pub, tm := setup()
	_ = tm

	o, _, err := svc.CreateOrder(context.Background(), terminationOf())

	require.NoError(t, err)
	assert.Equal(t, domain.StateAcknowledged, o.State, "driven over REST, like any order, when allocation is off")
	assert.Empty(t, pub.commands)
	assert.Len(t, repo.orders, 1)
}

func TestCreateOrder_ATerminationFailuresArePropagated(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(*fakeRepo, *fakePub)
	}{
		"find the sold order":        {func(r *fakeRepo, _ *fakePub) { r.findErrFrom = r.findCalls + 1 }},
		"list its requests":          {func(r *fakeRepo, _ *fakePub) { r.reqListErr = errBoom }},
		"list its activations":       {func(r *fakeRepo, _ *fakePub) { r.actListErr = errBoom }},
		"save the order in progress": {func(r *fakeRepo, _ *fakePub) { r.saveErr = errBoom }},
		"announce it in progress":    {func(_ *fakeRepo, p *fakePub) { p.err, p.failEvent = errBoom, 2 }},
		"store the deactivations":    {func(r *fakeRepo, _ *fakePub) { r.actCreateErr = errBoom }},
		"queue the deactivation":     {func(_ *fakeRepo, p *fakePub) { p.cmdErr = errBoom }},
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo, pub, _ := soldFibre(t)
			tc.arrange(repo, pub)

			_, _, err := svc.CreateOrder(context.Background(), terminationOf())

			assert.ErrorIs(t, err, errBoom)
		})
	}

	t.Run("a failed order that cannot be saved or announced", func(t *testing.T) {
		for _, arrange := range []func(*fakeRepo, *fakePub){
			func(r *fakeRepo, _ *fakePub) { r.saveErr = errBoom },
			func(_ *fakeRepo, p *fakePub) { p.err, p.failEvent = errBoom, 2 },
		} {
			svc, repo, pub, _ := soldFibre(t)
			arrange(repo, pub)
			req := terminationOf()
			req.Items[0].Terminates.OrderID = "ord-unknown"

			_, _, err := svc.CreateOrder(context.Background(), req)

			assert.ErrorIs(t, err, errBoom)
		}
	})
}

func TestApplyActivationResult_TheEndOfATerminationFailuresArePropagated(t *testing.T) {
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"find the sold order":     func(r *fakeRepo, _ *fakePub) { r.findErrFrom = r.findCalls + 2 },
		"save the released":       func(r *fakeRepo, _ *fakePub) { r.reqSaveErr = errBoom },
		"queue the release":       func(_ *fakeRepo, p *fakePub) { p.cmdErr = errBoom },
		"save the completed":      func(r *fakeRepo, _ *fakePub) { r.saveErr = errBoom },
		"announce the completion": func(_ *fakeRepo, p *fakePub) { p.err, p.failEvent = errBoom, 3 },
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo, pub, _ := soldFibre(t)
			_, _, err := svc.CreateOrder(context.Background(), terminationOf())
			require.NoError(t, err)
			d := deactivations(pub)[0].activation
			arrange(repo, pub)

			err = svc.ApplyActivationResult(context.Background(), domain.ActivationResult{
				ExternalID: d.ExternalID, State: domain.ActivationCompleted, Deactivation: true})

			assert.ErrorIs(t, err, errBoom)
		})
	}
}

func TestApplyActivationResult_ADeactivationAfterTheTerminationLeftProgressChangesNothing(t *testing.T) {
	svc, repo, pub, _ := soldFibre(t)
	ctx := context.Background()
	o, _, err := svc.CreateOrder(ctx, terminationOf())
	require.NoError(t, err)
	d := deactivations(pub)[0].activation
	cancelled := repo.orders[o.ID]
	cancelled.State = domain.StateCancelled
	repo.orders[o.ID] = cancelled
	pub.events, pub.commands = nil, nil

	require.NoError(t, svc.ApplyActivationResult(ctx, domain.ActivationResult{
		ExternalID: d.ExternalID, State: domain.ActivationCompleted, Deactivation: true}))

	assert.Empty(t, pub.events)
	assert.Empty(t, cancels(pub))
}

func TestCreateOrder_AReleaseThatFailsAtOnceIsPropagated(t *testing.T) {
	svc, repo, _, _ := soldFibre(t)
	repo.activations = nil // held resources, nothing configured: the release is immediate
	repo.reqSaveErr = errBoom

	_, _, err := svc.CreateOrder(context.Background(), terminationOf())

	assert.ErrorIs(t, err, errBoom)
}
