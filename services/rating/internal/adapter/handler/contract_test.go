package handler_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

// The event the service reads is the one docs/interfaces/order-management.json documents, with
// the fields it reads (orderId, customerId, items) and this service named as a consumer.
func TestConsumedEventIsDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "order-management.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	doc, ok := iface[rabbitmq.EvtOrderManagementCompleted]
	require.True(t, ok)
	for _, f := range []string{"orderId", "customerId", "items"} {
		assert.Contains(t, doc.Payload, f, "%s documents %s", rabbitmq.EvtOrderManagementCompleted, f)
	}
	assert.Contains(t, doc.Description, "services/rating", "the event names its consumer")
	assert.True(t, strings.Contains(doc.Description, "q.rating"))
}

// The cancelled event is documented with the fields the service reads and this service named as a
// consumer of it, with its queue and the switch that turns the consumer on.
func TestCancelledEventIsDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "order-management.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	doc, ok := iface[rabbitmq.EvtOrderManagementCancelled]
	require.True(t, ok)
	for _, f := range []string{"orderId", "result"} {
		assert.Contains(t, doc.Payload, f)
	}
	assert.Contains(t, doc.Description, "services/rating from q.rating.cancel")
	assert.Contains(t, doc.Description, "RATING_ORDER_CANCEL_QUEUE")
}
