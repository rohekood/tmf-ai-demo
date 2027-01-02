package usecase_test

import (
	"context"
	"fmt"
	"testing"
	"time"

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

// retriedFibre is the product order "ord-1" whose service order failed (its resource order was
// refused) and whose retry for the ticket was fulfilled: the services exist under the retry.
func retriedFibre(t *testing.T) (*usecase.Service, *fakeRepo, *fakePub, domain.Order, domain.Order) {
	t.Helper()
	svc, repo, pub := allocating()
	original, _, err := svc.CreateOrder(context.Background(), broadband(1, false))
	require.NoError(t, err)
	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestFailed, "no port")))
	require.Equal(t, domain.StateFailed, repo.orders[original.ID].State)
	retry := retried(t, svc, repo, original.ID, retryTicket, t0.Add(time.Minute))
	activated(t, svc, repo, retry.ID)
	require.Equal(t, domain.StateCompleted, repo.orders[retry.ID].State)
	pub.events, pub.commands = nil, nil
	return svc, repo, pub, repo.orders[original.ID], repo.orders[retry.ID]
}

// retried places the retry of the failed order for the ticket and stamps its creation time.
func retried(t *testing.T, svc *usecase.Service, repo *fakeRepo, failedID, ticket string, at time.Time) domain.Order {
	t.Helper()
	// RetryFailedOrder places no retry beside a live order (TestRetryFailedOrder_NotBesideALiveOrder);
	// this is the state of data stored before that rule: the live orders are out of the way while it runs.
	saved := map[string]string{}
	for id, o := range repo.orders {
		if o.OrderID == repo.orders[failedID].OrderID && o.State != domain.StateFailed && o.State != domain.StateCancelled {
			saved[id] = o.State
			setState(repo, id, domain.StateFailed)
		}
	}
	require.NoError(t, svc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: ticket, ServiceOrderID: failedID}))
	for id, st := range saved {
		setState(repo, id, st)
	}
	o, ok := retryOf(repo, ticket)
	require.True(t, ok)
	o.CreatedAt = at
	repo.orders[o.ID] = o
	return o
}

func setState(repo *fakeRepo, id, state string) {
	o := repo.orders[id]
	o.State = state
	repo.orders[id] = o
}

func TestCreateOrder_ATerminationOfAProductWhoseRetryCompletedTargetsTheRetry(t *testing.T) {
	svc, repo, pub, original, retry := retriedFibre(t)
	ctx := context.Background()
	var retryActivation string
	for _, a := range repo.activations {
		if a.ServiceOrderID == retry.ID {
			retryActivation = a.ExternalID
		}
	}
	require.NotEmpty(t, retryActivation)

	o, created, err := svc.CreateOrder(ctx, terminationOf())

	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, domain.StateInProgress, o.State)
	require.Len(t, deactivations(pub), 1, "the retry's RFS is configured on the network")
	assert.Equal(t, retryActivation, deactivations(pub)[0].activation.TargetExternalID)
	assert.Empty(t, cancels(pub), "the resources are given back once the service is down")

	require.NoError(t, svc.ApplyActivationResult(ctx, result(domain.ResourceExternalID(o.ID, "1.2"), domain.ActivationCompleted, "")))

	assert.Equal(t, domain.StateCompleted, repo.orders[o.ID].State)
	require.Len(t, cancels(pub), 1, "the retry's resource order is released, not the failed original's")
	assert.Equal(t, domain.ResourceExternalID(retry.ID, "i1.2"), cancels(pub)[0].request.ExternalID)
	assert.NotEqual(t, original.ID, retry.ID)

	// a redelivery of the delete order is idempotent
	again, created, err := svc.CreateOrder(ctx, terminationOf())
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, o.ID, again.ID)
	assert.Len(t, deactivations(pub), 1)
	assert.Len(t, cancels(pub), 1)
}

func TestCreateOrder_ATerminationOfAProductWhoseRetryEndedWithoutServicesHasNothingToUndo(t *testing.T) {
	for _, final := range []string{domain.StateFailed, domain.StateCancelled} {
		t.Run(final, func(t *testing.T) {
			svc, repo, pub, _, retry := retriedFibre(t)
			setState(repo, retry.ID, final)

			got, _, err := svc.CreateOrder(context.Background(), terminationOf())

			require.NoError(t, err)
			assert.Equal(t, domain.StateCompleted, got.State)
			assert.Empty(t, deactivations(pub))
			assert.Empty(t, cancels(pub))
		})
	}
}

func TestCreateOrder_ATerminationWhileTheRetryIsStillRunningFailsWithTheReason(t *testing.T) {
	svc, repo, pub, _, retry := retriedFibre(t)
	setState(repo, retry.ID, domain.StateInProgress)

	got, _, err := svc.CreateOrder(context.Background(), terminationOf())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Contains(t, got.Reason, "inProgress, not at the end of its fulfilment")
	assert.Empty(t, deactivations(pub))
	assert.Empty(t, cancels(pub))
}

func TestCreateOrder_ATerminationSkipsANewerRetryThatEnded(t *testing.T) {
	for _, final := range []string{domain.StateFailed, domain.StateCancelled} {
		t.Run(final, func(t *testing.T) {
			svc, repo, pub, _, first := retriedFibre(t)
			ctx := context.Background()
			// a second ticket retried the same failed order later, and it ended: the older retry still holds the services
			var failedID string
			for _, o := range repo.orders {
				if o.ExternalID == "ord-1" {
					failedID = o.ID
				}
			}
			second := retried(t, svc, repo, failedID, retryTicket2, t0.Add(2*time.Minute))
			setState(repo, second.ID, final)
			pub.events, pub.commands = nil, nil

			o, _, err := svc.CreateOrder(ctx, terminationOf())

			require.NoError(t, err)
			assert.Equal(t, domain.StateInProgress, o.State)
			require.Len(t, deactivations(pub), 1)
			var firstActivation string
			for _, a := range repo.activations {
				if a.ServiceOrderID == first.ID {
					firstActivation = a.ExternalID
				}
			}
			assert.Equal(t, firstActivation, deactivations(pub)[0].activation.TargetExternalID)
		})
	}
}

func TestCreateOrder_ATerminationSkipsAFailedOlderRetry(t *testing.T) {
	svc, repo, pub, _, first := retriedFibre(t)
	var failedID string
	for _, o := range repo.orders {
		if o.ExternalID == "ord-1" {
			failedID = o.ID
		}
	}
	second := retried(t, svc, repo, failedID, retryTicket2, t0.Add(2*time.Minute))
	setState(repo, first.ID, domain.StateFailed)
	activated(t, svc, repo, second.ID)
	pub.events, pub.commands = nil, nil

	_, _, err := svc.CreateOrder(context.Background(), terminationOf())

	require.NoError(t, err)
	require.Len(t, deactivations(pub), 1)
	var want string
	for _, a := range repo.activations {
		if a.ServiceOrderID == second.ID {
			want = a.ExternalID
		}
	}
	assert.Equal(t, want, deactivations(pub)[0].activation.TargetExternalID)
}

func TestCreateOrder_ATerminationOfTwoLiveRetriesTargetsTheNewestOne(t *testing.T) {
	svc, repo, pub, original, first := retriedFibre(t)
	ctx := context.Background()
	second := retried(t, svc, repo, original.ID, retryTicket2, t0.Add(2*time.Minute))
	activated(t, svc, repo, second.ID)
	require.Equal(t, domain.StateCompleted, repo.orders[first.ID].State)
	require.Equal(t, domain.StateCompleted, repo.orders[second.ID].State)
	var want string
	for _, a := range repo.activations {
		if a.ServiceOrderID == second.ID {
			want = a.ExternalID
		}
	}
	require.NotEmpty(t, want)
	pub.events, pub.commands = nil, nil

	o, _, err := svc.CreateOrder(ctx, terminationOf())

	require.NoError(t, err)
	require.Len(t, deactivations(pub), 1)
	assert.Equal(t, want, deactivations(pub)[0].activation.TargetExternalID, "the newest live retry holds the services")
	require.NoError(t, svc.ApplyActivationResult(ctx, result(domain.ResourceExternalID(o.ID, "1.2"), domain.ActivationCompleted, "")))
	require.Len(t, cancels(pub), 1)
	assert.Equal(t, domain.ResourceExternalID(second.ID, "i1.2"), cancels(pub)[0].request.ExternalID)
}

func TestCreateOrder_ATerminationOfAnOrderThatDidNotFailIgnoresOtherOrdersOfTheProduct(t *testing.T) {
	svc, repo, pub, original, _ := retriedFibre(t)
	setState(repo, original.ID, domain.StateCompleted)

	got, _, err := svc.CreateOrder(context.Background(), terminationOf())

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Empty(t, deactivations(pub), "the order itself holds the services, not a later one")
}

func TestCreateOrder_ATerminationLooksAtTheRetriesOfTheProductOrderUpToTheLimit(t *testing.T) {
	svc, repo, _, _, _ := retriedFibre(t)

	_, _, err := svc.CreateOrder(context.Background(), terminationOf())

	require.NoError(t, err)
	assert.Equal(t, "ord-1", repo.listed.OrderID)
	assert.Equal(t, 100, repo.listed.Limit)
}

func TestCreateOrder_ATerminationFindsTheRetryOfAnOrderStoredWithoutAnOrderID(t *testing.T) {
	svc, repo, pub, original, _ := retriedFibre(t)
	o := repo.orders[original.ID]
	o.OrderID = ""
	repo.orders[o.ID] = o

	_, _, err := svc.CreateOrder(context.Background(), terminationOf())

	require.NoError(t, err)
	assert.Len(t, deactivations(pub), 1, "the product order id of such an order is its externalId")
}

func TestCreateOrder_ATerminationFailsWhenTheRetriesCannotBeListed(t *testing.T) {
	svc, repo, _, _, _ := retriedFibre(t)
	repo.lsErr = errBoom

	_, _, err := svc.CreateOrder(context.Background(), terminationOf())

	require.ErrorIs(t, err, errBoom)
}

// An order none of whose items needs a pool resource stays acknowledged for good: it is announced
// with nothingToFulfil (Order Management lets its product be terminated), and its termination has
// nothing to take down, so the delete order completes at once, releasing nothing.
func TestCreateOrder_ANewOrderWithNoResourceItemIsAnnouncedAsNothingToFulfil(t *testing.T) {
	ctx := context.Background()
	t.Run("only a CFS and a router RFS", func(t *testing.T) {
		svc, repo, pub := allocating()
		r := broadband(0, true)

		o, _, err := svc.CreateOrder(ctx, r)

		require.NoError(t, err)
		assert.Equal(t, domain.StateAcknowledged, repo.orders[o.ID].State)
		require.Len(t, pub.events, 1)
		assert.True(t, pub.events[0].order.NothingToFulfil)
	})
	t.Run("a GPON item has something to fulfil", func(t *testing.T) {
		svc, _, pub := allocating()

		_, _, err := svc.CreateOrder(ctx, broadband(1, true))

		require.NoError(t, err)
		require.Len(t, pub.events, 2)
		assert.False(t, pub.events[0].order.NothingToFulfil)
		assert.False(t, pub.events[1].order.NothingToFulfil)
	})
	t.Run("an order driven over REST (allocation off) is not announced as nothing to fulfil", func(t *testing.T) {
		svc, _, pub, _ := setup()

		_, _, err := svc.CreateOrder(ctx, broadband(0, true))

		require.NoError(t, err)
		assert.False(t, pub.events[0].order.NothingToFulfil)
	})
	t.Run("a termination is not", func(t *testing.T) {
		svc, _, pub, _ := soldFibre(t)

		_, _, err := svc.CreateOrder(ctx, terminationOf())

		require.NoError(t, err)
		for _, e := range pub.events {
			assert.False(t, e.order.NothingToFulfil)
		}
	})
}

func TestCreateOrder_ATerminationOfAnOrderWithNoResourceItemHasNothingToTakeDown(t *testing.T) {
	svc, repo, pub := allocating()
	ctx := context.Background()
	sold, _, err := svc.CreateOrder(ctx, broadband(0, true))
	require.NoError(t, err)
	require.Equal(t, domain.StateAcknowledged, repo.orders[sold.ID].State)
	pub.events, pub.commands = nil, nil

	got, _, err := svc.CreateOrder(ctx, terminationOf())

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Empty(t, deactivations(pub))
	assert.Empty(t, cancels(pub))
	assert.Equal(t, domain.StateAcknowledged, repo.orders[sold.ID].State, "the sold order is not touched")
}

// Safety net: an acknowledged original that does hold a resource request is under way, not idle, so
// the delete order fails as for any order not at the end of its fulfilment; and a lookup that fails
// is not taken for "no request".
func TestCreateOrder_ATerminationOfAnAcknowledgedOrderWithAResourceRequestFailsAndLookupFailuresPropagate(t *testing.T) {
	svc, repo, pub := allocating()
	ctx := context.Background()
	sold, _, err := svc.CreateOrder(ctx, broadband(0, true))
	require.NoError(t, err)
	repo.requests = append(repo.requests, domain.ResourceRequest{ExternalID: "x", ServiceOrderID: sold.ID, ItemID: "i1.1"})

	got, _, err := svc.CreateOrder(ctx, terminationOf())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Contains(t, got.Reason, "is acknowledged, not at the end of its fulfilment")
	assert.Empty(t, cancels(pub))

	repo.reqListErr = errBoom
	req := terminationOf()
	req.ExternalID = "term-2"
	_, _, err = svc.CreateOrder(ctx, req)
	assert.ErrorIs(t, err, errBoom)
}

// The second retry is placed a second retry at the very instant of the first (a completed one), the
// case a created_at sort cannot tell apart, and the orders are listed in both directions.
func TestCreateOrder_ATerminationOfRetriesCreatedAtTheSameInstantIsDeterministic(t *testing.T) {
	for _, oldestFirst := range []bool{false, true} {
		for _, tc := range []struct {
			name           string
			completeSecond bool // the second retry completes too (else it is still running)
			wantFirst      bool // the first retry's activation is the target
		}{
			{"a completed retry beats a running one", false, true},
			{"two completed retries: the greater externalId", true, false},
		} {
			t.Run(fmt.Sprintf("%s/oldestFirst=%t", tc.name, oldestFirst), func(t *testing.T) {
				svc, repo, pub, original, first := retriedFibre(t)
				second := retried(t, svc, repo, original.ID, retryTicket2, first.CreatedAt)
				if tc.completeSecond {
					activated(t, svc, repo, second.ID)
				}
				require.Equal(t, first.CreatedAt, repo.orders[second.ID].CreatedAt)
				repo.listOldestFirst = oldestFirst
				pub.events, pub.commands = nil, nil

				o, _, err := svc.CreateOrder(context.Background(), terminationOf())

				require.NoError(t, err)
				require.Equal(t, domain.StateInProgress, o.State, o.Reason)
				target := second.ID
				if tc.wantFirst {
					target = first.ID
				}
				var want string
				for _, a := range repo.activations {
					if a.ServiceOrderID == target {
						want = a.ExternalID
					}
				}
				require.NotEmpty(t, want)
				require.Len(t, deactivations(pub), 1)
				assert.Equal(t, want, deactivations(pub)[0].activation.TargetExternalID)
			})
		}
	}
}
