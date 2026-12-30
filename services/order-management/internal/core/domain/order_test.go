package domain_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-management/internal/core/domain"
)

func TestCreateCommand_Validate(t *testing.T) {
	require.NoError(t, domain.CreateCommand{SagaID: uuid.NewString()}.Validate())
	for _, id := range []string{"", "SAGA_1", "not-a-uuid"} {
		err := domain.CreateCommand{SagaID: id}.Validate()
		require.ErrorIs(t, err, domain.ErrInvalidCommand, "sagaId %q", id)
	}
}

func TestNewOrder_AcknowledgedWithAFreshUUID(t *testing.T) {
	cmd := domain.CreateCommand{SagaID: uuid.NewString(), CartID: "c", CustomerID: "u", Cart: []byte(`{}`)}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))

	a, b := domain.NewOrder(cmd, at), domain.NewOrder(cmd, at)

	_, err := uuid.Parse(a.ID)
	require.NoError(t, err)
	assert.NotEqual(t, a.ID, b.ID)
	assert.Equal(t, domain.StateAcknowledged, a.State)
	assert.Equal(t, cmd.SagaID, a.SagaID)
	assert.Equal(t, "c", a.CartID)
	assert.Equal(t, "u", a.CustomerID)
	assert.Equal(t, time.UTC, a.CreatedAt.Location())
	assert.True(t, at.Equal(a.CreatedAt))
}

func TestCancelCommand_Validate(t *testing.T) {
	require.NoError(t, domain.CancelCommand{SagaID: uuid.NewString()}.Validate())
	require.NoError(t, domain.CancelCommand{SagaID: uuid.NewString(), OrderID: "not-a-uuid"}.Validate(), "an unknown orderId is answered, not rejected")
	for _, id := range []string{"", "SAGA_1"} {
		require.ErrorIs(t, domain.CancelCommand{SagaID: id}.Validate(), domain.ErrInvalidCommand, "sagaId %q", id)
	}
}

func TestCompleteCommand_Validate(t *testing.T) {
	require.NoError(t, domain.CompleteCommand{OrderID: uuid.NewString()}.Validate())
	for _, id := range []string{"", "not-a-uuid"} {
		require.ErrorIs(t, domain.CompleteCommand{OrderID: id}.Validate(), domain.ErrInvalidCommand, "orderId %q", id)
	}
}

func TestHoldCommand_Validate(t *testing.T) {
	require.NoError(t, domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: uuid.NewString()}}.Validate())
	require.ErrorIs(t, domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: "SAGA_1"}}.Validate(), domain.ErrInvalidCommand)
}

func TestNewHeldOrder_IsHeldWithTheReasonsAndOtherwiseLikeAnyOrder(t *testing.T) {
	cmd := domain.HoldCommand{
		CreateCommand: domain.CreateCommand{SagaID: uuid.NewString(), CartID: "c", CustomerID: "u", Cart: []byte(`{}`)},
		Reasons:       []string{"ARREARS"},
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	o := domain.NewHeldOrder(cmd, at)

	assert.Equal(t, domain.StateHeld, o.State)
	assert.Equal(t, cmd.SagaID, o.SagaID)
	assert.Equal(t, "u", o.CustomerID)
	assert.True(t, at.Equal(o.CreatedAt))
	_, err := uuid.Parse(o.ID)
	assert.NoError(t, err)
}

func TestReviewCommand_Validate(t *testing.T) {
	for _, d := range []string{domain.DecisionApproved, domain.DecisionRejected} {
		require.NoError(t, domain.ReviewCommand{OrderID: uuid.NewString(), Decision: d}.Validate(), d)
	}
	for _, c := range []domain.ReviewCommand{
		{OrderID: "nope", Decision: domain.DecisionApproved},
		{OrderID: uuid.NewString(), Decision: ""},
		{OrderID: uuid.NewString(), Decision: "maybe"},
	} {
		require.ErrorIs(t, c.Validate(), domain.ErrInvalidCommand, "%+v", c)
	}
}

// The transitions of a review decision (TMF622 ProductOrder.state): held -> inProgress on approval,
// held -> rejected on rejection. Repeating the decision that was taken is not an error (at-least-once
// delivery); the opposite decision, or an order that was never held, is a conflict that changes nothing.
func TestReview_Transitions(t *testing.T) {
	cases := []struct {
		state, decision, wantState, wantResult string
	}{
		{domain.StateHeld, domain.DecisionApproved, domain.StateInProgress, domain.ReviewResultApplied},
		{domain.StateInProgress, domain.DecisionApproved, domain.StateInProgress, domain.ReviewResultAlreadyApplied},
		{domain.StateCompleted, domain.DecisionApproved, domain.StateCompleted, domain.ReviewResultAlreadyApplied},
		{domain.StateRejected, domain.DecisionApproved, domain.StateRejected, domain.ReviewResultConflict},
		{domain.StateCancelled, domain.DecisionApproved, domain.StateCancelled, domain.ReviewResultConflict},
		{domain.StateAcknowledged, domain.DecisionApproved, domain.StateAcknowledged, domain.ReviewResultConflict},
		{domain.StateHeld, domain.DecisionRejected, domain.StateRejected, domain.ReviewResultApplied},
		{domain.StateRejected, domain.DecisionRejected, domain.StateRejected, domain.ReviewResultAlreadyApplied},
		{domain.StateInProgress, domain.DecisionRejected, domain.StateInProgress, domain.ReviewResultConflict},
		{domain.StateCompleted, domain.DecisionRejected, domain.StateCompleted, domain.ReviewResultConflict},
		{domain.StateCancelled, domain.DecisionRejected, domain.StateCancelled, domain.ReviewResultConflict},
		{domain.StateAcknowledged, domain.DecisionRejected, domain.StateAcknowledged, domain.ReviewResultConflict},
	}
	for _, tc := range cases {
		state, result := domain.Review(tc.state, tc.decision)
		assert.Equal(t, tc.wantState, state, "%s + %s", tc.state, tc.decision)
		assert.Equal(t, tc.wantResult, result, "%s + %s", tc.state, tc.decision)
	}
}

func TestFulfilmentCommand_Validate(t *testing.T) {
	ok := domain.FulfilmentCommand{ServiceOrderID: uuid.NewString(), OrderID: uuid.NewString(), State: domain.FulfilmentInProgress, At: time.Now()}
	require.NoError(t, ok.Validate())

	for name, mutate := range map[string]func(*domain.FulfilmentCommand){
		"service order id": func(c *domain.FulfilmentCommand) { c.ServiceOrderID = "so-1" },
		"order id":         func(c *domain.FulfilmentCommand) { c.OrderID = "" },
		"state":            func(c *domain.FulfilmentCommand) { c.State = "held" },
		"no date":          func(c *domain.FulfilmentCommand) { c.At = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			c := ok
			mutate(&c)
			assert.ErrorIs(t, c.Validate(), domain.ErrInvalidCommand)
		})
	}
}

func TestFulfilment_FalloutIsAFailedServiceOrder(t *testing.T) {
	assert.True(t, domain.Fulfilment{State: domain.FulfilmentFailed}.Fallout())
	for _, s := range []string{domain.FulfilmentAcknowledged, domain.FulfilmentInProgress, domain.FulfilmentCompleted, domain.FulfilmentCancelled} {
		assert.False(t, domain.Fulfilment{State: s}.Fallout(), s)
	}
}

// ApplyFulfilment: the service order's states only move forward; whatever order the events
// arrive in, an older one or a repeat changes nothing.
func TestApplyFulfilment(t *testing.T) {
	so := uuid.NewString()
	rec := func(state string) *domain.Fulfilment { return &domain.Fulfilment{ServiceOrderID: so, State: state} }
	cases := []struct {
		name    string
		current *domain.Fulfilment
		state   string
		so      string
		want    string
	}{
		{"first report", nil, domain.FulfilmentInProgress, so, domain.FulfilmentApplied},
		{"ack to in progress", rec("acknowledged"), "inProgress", so, domain.FulfilmentApplied},
		{"in progress to completed", rec("inProgress"), "completed", so, domain.FulfilmentApplied},
		{"in progress to failed", rec("inProgress"), "failed", so, domain.FulfilmentApplied},
		{"ack to cancelled", rec("acknowledged"), "cancelled", so, domain.FulfilmentApplied},
		{"skipping a state is applied", rec("acknowledged"), "completed", so, domain.FulfilmentApplied},
		{"redelivery", rec("inProgress"), "inProgress", so, domain.FulfilmentDuplicate},
		{"redelivered final", rec("failed"), "failed", so, domain.FulfilmentDuplicate},
		{"older after newer", rec("inProgress"), "acknowledged", so, domain.FulfilmentStale},
		{"older after final", rec("completed"), "inProgress", so, domain.FulfilmentStale},
		{"another final never replaces a final", rec("completed"), "failed", so, domain.FulfilmentStale},
		{"another service order", rec("inProgress"), "completed", uuid.NewString(), domain.FulfilmentStale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, domain.ApplyFulfilment(tc.current, domain.FulfilmentCommand{ServiceOrderID: tc.so, State: tc.state}))
		})
	}
}

// A retry of a failed service order (Service Ordering places a new service order for the product order
// when the fallout ticket is resolved with retry) supersedes the failed one: its events, which are
// newer, replace the recorded failure, while the events of the superseded order (a redelivery, one
// that arrives late) never replace the retry's.
func TestApplyFulfilment_ARetrySupersedesAFailedServiceOrder(t *testing.T) {
	first, retry, second := uuid.NewString(), uuid.NewString(), uuid.NewString()
	at := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	failed := &domain.Fulfilment{ServiceOrderID: first, State: domain.FulfilmentFailed, At: at}
	cmd := func(so, state string, at time.Time) domain.FulfilmentCommand {
		return domain.FulfilmentCommand{ServiceOrderID: so, State: state, At: at}
	}
	later := at.Add(time.Hour)

	for _, state := range []string{"acknowledged", "inProgress", "completed", "failed", "cancelled"} {
		assert.Equal(t, domain.FulfilmentApplied, domain.ApplyFulfilment(failed, cmd(retry, state, later)), "the retry's %s replaces the failure", state)
	}
	assert.Equal(t, domain.FulfilmentStale, domain.ApplyFulfilment(failed, cmd(retry, "acknowledged", at)), "not newer than the failure: not a retry")
	assert.Equal(t, domain.FulfilmentStale, domain.ApplyFulfilment(failed, cmd(retry, "acknowledged", at.Add(-time.Hour))))

	// The retry fails too and the first order's failed event is delivered again: the newest stands.
	retryFailed := &domain.Fulfilment{ServiceOrderID: retry, State: domain.FulfilmentFailed, At: later}
	assert.Equal(t, domain.FulfilmentStale, domain.ApplyFulfilment(retryFailed, cmd(first, "failed", at)))
	assert.Equal(t, domain.FulfilmentStale, domain.ApplyFulfilment(retryFailed, cmd(first, "inProgress", at)))
	assert.Equal(t, domain.FulfilmentApplied, domain.ApplyFulfilment(retryFailed, cmd(second, "acknowledged", later.Add(time.Hour))), "a second retry")

	// Only a failure is superseded: another order never replaces a completed, cancelled or running one.
	for _, state := range []string{"acknowledged", "inProgress", "completed", "cancelled"} {
		current := &domain.Fulfilment{ServiceOrderID: first, State: state, At: at}
		assert.Equal(t, domain.FulfilmentStale, domain.ApplyFulfilment(current, cmd(retry, "acknowledged", later)), state)
	}
}

func TestRequestCancel_OnlyACompletedOrderWithoutACompletedServiceOrderIsCancelled(t *testing.T) {
	fulfilmentIn := func(state string) *domain.Fulfilment {
		return &domain.Fulfilment{ServiceOrderID: uuid.NewString(), State: state}
	}
	tests := []struct {
		name   string
		order  domain.ProductOrder
		result string
		why    string
	}{
		{"completed, no service order yet", domain.ProductOrder{State: domain.StateCompleted}, domain.CancelResultCancelled, ""},
		{"completed, service order acknowledged", domain.ProductOrder{State: domain.StateCompleted, Fulfilment: fulfilmentIn(domain.FulfilmentAcknowledged)}, domain.CancelResultCancelled, ""},
		{"completed, service order in progress", domain.ProductOrder{State: domain.StateCompleted, Fulfilment: fulfilmentIn(domain.FulfilmentInProgress)}, domain.CancelResultCancelled, ""},
		{"completed, service order failed", domain.ProductOrder{State: domain.StateCompleted, Fulfilment: fulfilmentIn(domain.FulfilmentFailed)}, domain.CancelResultCancelled, ""},
		{"cancelled", domain.ProductOrder{State: domain.StateCancelled}, domain.CancelResultAlreadyCancelled, ""},
		{"completed, service order completed", domain.ProductOrder{State: domain.StateCompleted, Fulfilment: fulfilmentIn(domain.FulfilmentCompleted)}, "", "its service order is completed"},
		{"completed, installed by a technician", domain.ProductOrder{State: domain.StateCompleted, Installation: &domain.Installation{WorkOrderID: uuid.NewString()}}, "", "it is installed"},
		{"held", domain.ProductOrder{State: domain.StateHeld}, "", "held for credit review"},
		{"acknowledged", domain.ProductOrder{State: domain.StateAcknowledged}, "", "it is acknowledged"},
		{"inProgress", domain.ProductOrder{State: domain.StateInProgress}, "", "it is inProgress"},
		{"rejected", domain.ProductOrder{State: domain.StateRejected}, "", "it is rejected"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := domain.RequestCancel(tc.order)

			assert.Equal(t, tc.result, result)
			if tc.why == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, domain.ErrNotCancellable)
			assert.Contains(t, err.Error(), tc.why)
		})
	}
}

func TestInstallationCommand_ValidateAndForOrder(t *testing.T) {
	ok := domain.InstallationCommand{WorkOrderID: uuid.NewString(), OrderID: uuid.NewString(), State: domain.WorkOrderStateCompleted, CompletedAt: time.Now()}
	require.NoError(t, ok.Validate())
	assert.True(t, ok.ForOrder())

	for name, mutate := range map[string]func(*domain.InstallationCommand){
		"work order id": func(c *domain.InstallationCommand) { c.WorkOrderID = "wo-1" },
		"state":         func(c *domain.InstallationCommand) { c.State = "inProgress" },
		"no date":       func(c *domain.InstallationCommand) { c.CompletedAt = time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			c := ok
			mutate(&c)
			assert.ErrorIs(t, c.Validate(), domain.ErrInvalidCommand)
		})
	}
	// A visit booked by hand names no product order (or none of ours): valid, but not for an order.
	for _, id := range []string{"", "not-a-uuid"} {
		c := ok
		c.OrderID = id
		require.NoError(t, c.Validate())
		assert.False(t, c.ForOrder(), id)
	}
}

func TestApplyInstallation_IdempotentOnTheWorkOrderAndTheFirstVisitStands(t *testing.T) {
	wo := uuid.NewString()
	cmd := domain.InstallationCommand{WorkOrderID: wo}
	assert.Equal(t, domain.InstallationApplied, domain.ApplyInstallation(nil, cmd))
	assert.Equal(t, domain.InstallationDuplicate, domain.ApplyInstallation(&domain.Installation{WorkOrderID: wo}, cmd))
	assert.Equal(t, domain.InstallationOther, domain.ApplyInstallation(&domain.Installation{WorkOrderID: uuid.NewString()}, cmd))
}
