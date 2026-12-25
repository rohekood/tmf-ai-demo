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
