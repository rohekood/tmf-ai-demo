package usecase_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

// allocating returns a service with resource allocation on.
func allocating() (*usecase.Service, *fakeRepo, *fakePub) {
	repo, pub := newRepo(), &fakePub{}
	return usecase.New(repo, &fakeTM{}, pub,
		usecase.WithClock(func() time.Time { return t0 }), usecase.WithResourceAllocation(true)), repo, pub
}

// broadband is the order Order Decomposition makes of a fibre offering: the CFS, its GPON access
// RFS and, when cpe is set, the router's RFS (which needs no pool resource). rfs is how many
// GPON RFS items there are.
func broadband(rfs int, cpe bool) domain.OrderRequest {
	r := domain.OrderRequest{ExternalID: "ord-1", OrderID: "ord-1", SagaID: "saga-1", Items: []domain.ItemRequest{
		{ID: "i1.1", SpecificationID: "CFS_HSI", SpecificationType: "CustomerFacingServiceSpecification"},
	}}
	for n := 0; n < rfs; n++ {
		r.Items = append(r.Items, domain.ItemRequest{ID: "i1." + string(rune('2'+n)), SpecificationID: "RFS_GPON",
			SpecificationType: "ResourceFacingServiceSpecification"})
	}
	if cpe {
		r.Items = append(r.Items, domain.ItemRequest{ID: "i2.1", SpecificationID: "RFS_CPE",
			SpecificationType: "ResourceFacingServiceSpecification"})
	}
	return r
}

func creates(pub *fakePub) []command { return commandsOf(pub, domain.CmdResourceOrderCreate) }
func cancels(pub *fakePub) []command { return commandsOf(pub, domain.CmdResourceOrderCancel) }

func commandsOf(pub *fakePub, key string) []command {
	var out []command
	for _, c := range pub.commands {
		if c.routingKey == key {
			out = append(out, c)
		}
	}
	return out
}

func answer(externalID, state, reason string) domain.ResourceAnswer {
	return domain.ResourceAnswer{ExternalID: externalID, State: state, Reason: reason}
}

func result(externalID, state, reason string) domain.ActivationResult {
	return domain.ActivationResult{ExternalID: externalID, State: state, Reason: reason}
}

// activated allocates every resource order and passes every activation: the order completes.
func activated(t *testing.T, svc *usecase.Service, repo *fakeRepo, orderID string) {
	t.Helper()
	for _, r := range append([]domain.ResourceRequest(nil), repo.requests...) {
		if r.ServiceOrderID != orderID {
			continue
		}
		require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(r.ExternalID, domain.RequestCompleted, "")))
	}
	for _, a := range append([]domain.Activation(nil), repo.activations...) {
		if a.ServiceOrderID != orderID {
			continue
		}
		require.NoError(t, svc.ApplyActivationResult(context.Background(), result(a.ExternalID, domain.ActivationCompleted, "")))
	}
}

func TestCreateOrder_RequestsOneResourceOrderPerResourceFacingItem(t *testing.T) {
	svc, repo, pub := allocating()

	o, created, err := svc.CreateOrder(context.Background(), broadband(1, true))

	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, domain.StateInProgress, o.State, "fulfilment started")
	require.Len(t, pub.events, 2)
	assert.Equal(t, domain.StateAcknowledged, pub.events[0].order.State)
	assert.Equal(t, domain.StateInProgress, pub.events[1].order.State)
	assert.Equal(t, domain.StateAcknowledged, pub.events[1].previous)
	for _, it := range repo.orders[o.ID].Items {
		assert.Equal(t, domain.StateInProgress, it.State)
	}
	// RFS_GPON takes a port, a VLAN id and an ONT; RFS_CPE (a shipped device) and the CFS none.
	require.Len(t, creates(pub), 1)
	req := creates(pub)[0].request
	assert.Equal(t, o.ID+":i1.2", req.ExternalID, "the key is the service order and the item")
	assert.Equal(t, "i1.2", req.ItemID)
	assert.Equal(t, []string{"RS_PORT", "RS_VLAN", "RS_ONT"}, req.Specifications)
	assert.Equal(t, domain.RequestRequested, req.State)
	assert.Equal(t, repo.requests, []domain.ResourceRequest{req})
}

func TestCreateOrder_NoResourceFacingItemStaysAcknowledged(t *testing.T) {
	svc, repo, pub := allocating()
	r := request()

	o, _, err := svc.CreateOrder(context.Background(), r)

	require.NoError(t, err)
	assert.Equal(t, domain.StateAcknowledged, o.State)
	assert.Empty(t, pub.commands)
	assert.Empty(t, repo.requests)
	assert.Len(t, pub.events, 1)
}

func TestCreateOrder_AllocationOffLeavesTheStatesToREST(t *testing.T) {
	svc, repo, pub, _ := setup()

	o, _, err := svc.CreateOrder(context.Background(), broadband(1, false))

	require.NoError(t, err)
	assert.Equal(t, domain.StateAcknowledged, o.State)
	assert.Empty(t, pub.commands)
	assert.Empty(t, repo.requests)
}

func TestCreateOrder_RedeliveryRequestsNothingAgain(t *testing.T) {
	svc, repo, pub := allocating()
	first, _, err := svc.CreateOrder(context.Background(), broadband(2, false))
	require.NoError(t, err)

	again, created, err := svc.CreateOrder(context.Background(), broadband(2, false))

	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, again.ID)
	assert.Len(t, creates(pub), 2, "one command per RFS item, once")
	assert.Len(t, repo.requests, 2)
	assert.Len(t, pub.events, 2)
}

func TestCreateOrder_ItemIDOverTheLimitIsHashed(t *testing.T) {
	svc, _, pub := allocating()
	r := broadband(1, false)
	r.Items[1].ID = strings.Repeat("x", 120)

	o, _, err := svc.CreateOrder(context.Background(), r)

	require.NoError(t, err)
	key := creates(pub)[0].request.ExternalID
	assert.LessOrEqual(t, len(key), 128)
	assert.True(t, strings.HasPrefix(key, o.ID+":sha256-"), key)
}

func TestCreateOrder_FulfilmentStartFailuresRollBackTheWholeOrder(t *testing.T) {
	boom := errors.New("boom")
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"requests cannot be stored":  func(r *fakeRepo, _ *fakePub) { r.reqCreateErr = boom },
		"the order cannot be saved":  func(r *fakeRepo, _ *fakePub) { r.saveErr = boom },
		"inProgress cannot announce": func(_ *fakeRepo, p *fakePub) { p.err, p.failEvent = boom, 2 },
		"the command cannot queue":   func(_ *fakeRepo, p *fakePub) { p.cmdErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo, pub := allocating()
			arrange(repo, pub)

			_, _, err := svc.CreateOrder(context.Background(), broadband(1, false))

			assert.ErrorIs(t, err, boom, "the command is retried: the transaction rolled back")
		})
	}
}

// started is a stored order in progress with n GPON items and their requests.
func started(t *testing.T, n int) (*usecase.Service, *fakeRepo, *fakePub, domain.Order) {
	t.Helper()
	svc, repo, pub := allocating()
	o, _, err := svc.CreateOrder(context.Background(), broadband(n, false))
	require.NoError(t, err)
	pub.events, pub.commands = nil, nil
	return svc, repo, pub, o
}

func states(repo *fakeRepo) []string {
	var out []string
	for _, r := range repo.requests {
		out = append(out, r.State)
	}
	return out
}

func TestApplyResourceAnswer_CompletedStartsTheActivationWhenEveryRequestIsCompleted(t *testing.T) {
	svc, repo, pub, o := started(t, 2)
	ctx := context.Background()
	first, second := repo.requests[0].ExternalID, repo.requests[1].ExternalID

	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(first, domain.RequestCompleted, "")))
	assert.Equal(t, domain.StateInProgress, repo.orders[o.ID].State, "one of two RFS is not the order")
	assert.Empty(t, pub.events)
	assert.Empty(t, repo.activations)

	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(second, domain.RequestCompleted, "")))
	assert.Equal(t, domain.StateInProgress, repo.orders[o.ID].State, "allocated is not working: the service is not configured and tested yet")
	assert.Nil(t, repo.orders[o.ID].CompletedAt)
	assert.Empty(t, pub.events, "no state change: the order stays inProgress")
	assert.Equal(t, []string{domain.RequestCompleted, domain.RequestCompleted}, states(repo))
	assert.Empty(t, cancels(pub))
	// One activation per RFS item, in item order, keyed like the resource orders.
	cmds := commandsOf(pub, domain.CmdServiceActivationCreate)
	require.Len(t, cmds, 2)
	for i, c := range cmds {
		assert.Equal(t, o.ID+":"+repo.requests[i].ItemID, c.activation.ExternalID)
		assert.Equal(t, o.ID, c.activation.ServiceOrderID)
		assert.Equal(t, "RFS_GPON", c.activation.SpecificationID)
		assert.Equal(t, domain.ActivationRequested, c.activation.State)
	}
	assert.Equal(t, repo.activations, []domain.Activation{cmds[0].activation, cmds[1].activation})
}

func TestApplyResourceAnswer_ActivationCoversEveryRFSItemEvenOneThatNeedsNoResources(t *testing.T) {
	svc, repo, pub := allocating()
	o, _, err := svc.CreateOrder(context.Background(), broadband(1, true))
	require.NoError(t, err)

	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestCompleted, "")))

	cmds := commandsOf(pub, domain.CmdServiceActivationCreate)
	require.Len(t, cmds, 2, "the GPON access and the router: the CFS is not activated")
	assert.Equal(t, o.ID+":i1.2", cmds[0].activation.ExternalID)
	assert.Equal(t, o.ID+":i2.1", cmds[1].activation.ExternalID)
}

func TestApplyResourceAnswer_ARedeliveredLastAnswerRequestsNoSecondActivation(t *testing.T) {
	svc, repo, pub, _ := started(t, 1)
	ctx := context.Background()
	key := repo.requests[0].ExternalID
	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(key, domain.RequestCompleted, "")))
	pub.events, pub.commands = nil, nil

	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(key, domain.RequestCompleted, "")))

	assert.Empty(t, pub.commands)
	assert.Len(t, repo.activations, 1)
}

func TestApplyResourceAnswer_RedeliveryChangesNothing(t *testing.T) {
	svc, repo, pub, o := started(t, 1)
	activated(t, svc, repo, o.ID)
	pub.events, pub.commands = nil, nil

	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestCompleted, "")))

	assert.Equal(t, domain.StateCompleted, repo.orders[o.ID].State)
	assert.Empty(t, pub.events, "no second completion event")
	assert.Empty(t, pub.commands)
}

func TestApplyResourceAnswer_FailedFailsTheOrderAndReleasesTheOtherRequests(t *testing.T) {
	svc, repo, pub, o := started(t, 3)
	ctx := context.Background()
	a, b, c := repo.requests[0].ExternalID, repo.requests[1].ExternalID, repo.requests[2].ExternalID
	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(a, domain.RequestCompleted, "")))
	pub.events = nil

	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(b, domain.RequestFailed, "no free resource of RS_ONT in the pool")))

	got := repo.orders[o.ID]
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "resource allocation failed: no free resource of RS_ONT in the pool", got.Reason)
	require.Len(t, pub.events, 1)
	assert.Equal(t, domain.StateFailed, pub.events[0].order.State)
	assert.Equal(t, []string{domain.RequestReleased, domain.RequestFailed, domain.RequestReleased}, states(repo))
	// The completed sibling holds resources, the third may be allocated any moment: both are given back.
	released := cancels(pub)
	require.Len(t, released, 2)
	assert.Equal(t, a, released[0].request.ExternalID)
	assert.Equal(t, c, released[1].request.ExternalID)
	assert.Equal(t, got.Reason, released[0].reason)
	assert.Equal(t, "no free resource of RS_ONT in the pool", repo.requests[1].Reason)
}

func TestApplyResourceAnswer_FailedRedeliveryReleasesNothingAgain(t *testing.T) {
	svc, repo, pub, o := started(t, 2)
	ctx := context.Background()
	key := repo.requests[0].ExternalID
	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(key, domain.RequestFailed, "empty")))
	pub.events, pub.commands = nil, nil

	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(key, domain.RequestFailed, "empty")))
	// And the answer of the released sibling, whatever it is, changes nothing either.
	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(repo.requests[1].ExternalID, domain.RequestFailed, "empty")))

	assert.Equal(t, domain.StateFailed, repo.orders[o.ID].State)
	assert.Empty(t, pub.events)
	assert.Empty(t, pub.commands)
}

func TestApplyResourceAnswer_ALateCompletedAnswerOfAReleasedRequestReleasesAgain(t *testing.T) {
	svc, repo, pub, o := started(t, 2)
	ctx := context.Background()
	a, b := repo.requests[0].ExternalID, repo.requests[1].ExternalID
	// Out of order: the second RFS fails first, which releases the first while it is still being
	// allocated; then its completed answer arrives (the resource order exists and holds resources).
	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(b, domain.RequestFailed, "empty")))
	pub.events, pub.commands = nil, nil

	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(a, domain.RequestCompleted, "")))

	assert.Equal(t, domain.StateFailed, repo.orders[o.ID].State, "the order stays failed")
	assert.Empty(t, pub.events)
	require.Len(t, cancels(pub), 1)
	assert.Equal(t, a, cancels(pub)[0].request.ExternalID)
	assert.Equal(t, "the service order is failed", cancels(pub)[0].reason)
	assert.Equal(t, domain.RequestReleased, repo.requests[0].State)
}

func TestApplyResourceAnswer_ContradictoryAnswersAreIgnored(t *testing.T) {
	svc, repo, pub, _ := started(t, 2)
	ctx := context.Background()
	a, b := repo.requests[0].ExternalID, repo.requests[1].ExternalID
	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(a, domain.RequestCompleted, "")))
	pub.events, pub.commands = nil, nil

	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(a, domain.RequestFailed, "x")), "failed after completed")
	assert.Equal(t, []string{domain.RequestCompleted, domain.RequestRequested}, states(repo))

	// A resource order answers once; a second, different answer is a bug upstream, not a state change.
	repo.requests[1].State = domain.RequestFailed
	require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(b, domain.RequestCompleted, "")), "completed after failed")
	assert.Equal(t, domain.RequestFailed, repo.requests[1].State)
	assert.Empty(t, pub.events)
	assert.Empty(t, pub.commands)
}

func TestApplyResourceAnswer_AnOrderThisServiceDidNotRequestIsIgnored(t *testing.T) {
	svc, repo, pub, o := started(t, 1)

	err := svc.ApplyResourceAnswer(context.Background(), answer("someone-elses", domain.RequestCompleted, ""))

	require.NoError(t, err)
	assert.Equal(t, domain.StateInProgress, repo.orders[o.ID].State)
	assert.Empty(t, pub.events)
}

func TestApplyResourceAnswer_AnOrderThatLeftInProgressIsNotMoved(t *testing.T) {
	svc, repo, pub, o := started(t, 1)
	// A REST cancel got there first (its release is queued with it); the answer still being in
	// flight must not move the cancelled order.
	cancelled := repo.orders[o.ID]
	cancelled.State = domain.StateCancelled
	repo.orders[o.ID] = cancelled

	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestCompleted, "")))
	repo.requests[0].State = domain.RequestRequested
	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestFailed, "x")))

	assert.Equal(t, domain.StateCancelled, repo.orders[o.ID].State)
	assert.Empty(t, pub.events)
}

func TestApplyResourceAnswer_LongReasonIsTruncated(t *testing.T) {
	svc, repo, _, o := started(t, 1)

	require.NoError(t, svc.ApplyResourceAnswer(context.Background(),
		answer(repo.requests[0].ExternalID, domain.RequestFailed, strings.Repeat("é", 400))))

	assert.Len(t, []rune(repo.orders[o.ID].Reason), 256)
}

func TestApplyResourceAnswer_AFailureWithoutAReasonStillNamesTheCause(t *testing.T) {
	svc, repo, _, o := started(t, 1)

	require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(repo.requests[0].ExternalID, domain.RequestFailed, "")))

	assert.Equal(t, "resource allocation failed", repo.orders[o.ID].Reason)
}

func TestApplyResourceAnswer_Failures(t *testing.T) {
	boom := errors.New("boom")
	ctx := context.Background()
	t.Run("invalid answer", func(t *testing.T) {
		svc, _, _, _ := started(t, 1)
		assert.ErrorIs(t, svc.ApplyResourceAnswer(ctx, domain.ResourceAnswer{State: domain.RequestCompleted}), domain.ErrInvalidRequest)
		long := strings.Repeat("x", 129)
		assert.ErrorIs(t, svc.ApplyResourceAnswer(ctx, answer(long, domain.RequestCompleted, "")), domain.ErrInvalidRequest)
	})
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"find request":     func(r *fakeRepo, _ *fakePub) { r.reqFindErr = boom },
		"find order":       func(r *fakeRepo, _ *fakePub) { r.findErr = boom },
		"list requests":    func(r *fakeRepo, _ *fakePub) { r.reqListErr = boom },
		"save request":     func(r *fakeRepo, _ *fakePub) { r.reqSaveErr = boom },
		"save order":       func(r *fakeRepo, _ *fakePub) { r.saveErr = boom },
		"publish the move": func(_ *fakeRepo, p *fakePub) { p.err = boom },
	} {
		for _, state := range []string{domain.RequestCompleted, domain.RequestFailed} {
			if state == domain.RequestCompleted && (name == "save order" || name == "publish the move") {
				continue // a completed answer moves no order any more: the activation's result does
			}
			t.Run(name+" "+state, func(t *testing.T) {
				svc, repo, pub, _ := started(t, 1)
				arrange(repo, pub)
				assert.ErrorIs(t, svc.ApplyResourceAnswer(ctx, answer(repo.requests[0].ExternalID, state, "x")), boom)
			})
		}
	}
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"create the activations": func(r *fakeRepo, _ *fakePub) { r.actCreateErr = boom },
		"queue the activation":   func(_ *fakeRepo, p *fakePub) { p.cmdErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo, pub, _ := started(t, 1)
			arrange(repo, pub)
			assert.ErrorIs(t, svc.ApplyResourceAnswer(ctx, answer(repo.requests[0].ExternalID, domain.RequestCompleted, "")), boom)
		})
	}
	t.Run("release of the others fails", func(t *testing.T) {
		svc, repo, pub, _ := started(t, 2)
		pub.cmdErr = boom
		assert.ErrorIs(t, svc.ApplyResourceAnswer(ctx, answer(repo.requests[0].ExternalID, domain.RequestFailed, "x")), boom)
	})
	t.Run("re-release of a released request fails", func(t *testing.T) {
		svc, repo, pub, _ := started(t, 2)
		require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(repo.requests[1].ExternalID, domain.RequestFailed, "x")))
		pub.cmdErr = boom
		assert.ErrorIs(t, svc.ApplyResourceAnswer(ctx, answer(repo.requests[0].ExternalID, domain.RequestCompleted, "")), boom)
	})
}

func TestTransition_FailedOrCancelledGivesBackWhatTheResourceOrdersHold(t *testing.T) {
	for _, to := range []string{domain.StateCancelled, domain.StateFailed} {
		t.Run(to, func(t *testing.T) {
			svc, repo, pub, o := started(t, 3)
			ctx := context.Background()
			require.NoError(t, svc.ApplyResourceAnswer(ctx, answer(repo.requests[0].ExternalID, domain.RequestCompleted, "")))
			repo.requests[2].State = domain.RequestFailed
			pub.events = nil

			got, err := svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: to, Reason: "operator"})

			require.NoError(t, err)
			assert.Equal(t, to, got.State)
			assert.Equal(t, []string{domain.RequestReleased, domain.RequestReleased, domain.RequestFailed}, states(repo))
			released := cancels(pub)
			require.Len(t, released, 2, "the completed and the requested one; the failed one holds nothing")
			assert.Equal(t, repo.requests[0].ExternalID, released[0].request.ExternalID)
			assert.Equal(t, "operator", released[0].reason)

			// The same request again is the idempotent no-op it always was: nothing more is released.
			pub.commands = nil
			_, err = svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: to, Reason: "operator"})
			require.NoError(t, err)
			assert.Empty(t, pub.commands)
		})
	}
}

func TestTransition_CompletedGivesNothingBack(t *testing.T) {
	svc, repo, pub, o := started(t, 1)
	activated(t, svc, repo, o.ID)
	pub.commands = nil

	_, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateCancelled})

	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "a completed order is final")
	assert.Empty(t, cancels(pub))
}

func TestTransition_ReleaseFailuresRollBack(t *testing.T) {
	boom := errors.New("boom")
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"list":    func(r *fakeRepo, _ *fakePub) { r.reqListErr = boom },
		"save":    func(r *fakeRepo, _ *fakePub) { r.reqSaveErr = boom },
		"command": func(_ *fakeRepo, p *fakePub) { p.cmdErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			svc, repo, pub, o := started(t, 1)
			arrange(repo, pub)
			_, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateCancelled})
			assert.ErrorIs(t, err, boom)
		})
	}
}
