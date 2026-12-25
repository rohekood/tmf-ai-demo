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

// The events the service reads are the ones docs/interfaces/order-management.json documents, with
// the fields it reads (orderId, customerId, items) and this service named as a consumer.
func TestConsumedEventsAreDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "order-management.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	for key, fields := range map[string][]string{
		rabbitmq.EvtOrderManagementCreated:   {"orderId", "customerId"},
		rabbitmq.EvtOrderManagementCompleted: {"orderId", "customerId", "items"},
	} {
		doc, ok := iface[key]
		require.True(t, ok, key)
		for _, f := range fields {
			assert.Contains(t, doc.Payload, f, "%s documents %s", key, f)
		}
		assert.True(t, strings.Contains(doc.Description, "services/customer-engagement"), "%s names its consumer", key)
	}
}
