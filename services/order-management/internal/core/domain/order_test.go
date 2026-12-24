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
