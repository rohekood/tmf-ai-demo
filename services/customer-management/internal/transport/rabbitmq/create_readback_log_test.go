package rabbitmq

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The create committed but the read-back failed: the handler still succeeds (replying with the
// built entity) and logs a warning that names the customer and the error.
func TestHandleOnboardCustomer_ReadBackFailureIsLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h, repo, _, evt := newFlowHandlers()
	repo.On("CreateCustomer", mock.Anything, mock.Anything).Return(nil)
	repo.On("GetCustomer", mock.Anything, "c-readback").Return(nil, errors.New("replica gone"))
	evt.On("Publish", mock.Anything, EvtCustomerCreated, mock.Anything).Return(nil)

	err := h.HandleOnboardCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-readback","name":"x"}`)})

	require.NoError(t, err)
	assert.Contains(t, logs.String(), "level=WARN")
	assert.Contains(t, logs.String(), "read-back failed")
	assert.Contains(t, logs.String(), "customer_id=c-readback")
	assert.Contains(t, logs.String(), "replica gone")
}
