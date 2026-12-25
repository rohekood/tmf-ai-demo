package usecase

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func repoFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "..", ".."}, parts...)...))
	require.NoError(t, err)
	return b
}

// TestConsumedEventMatchesThePublishedContract pins what Service Inventory reads to what Service
// Ordering publishes: every key the service consumes of evt.service.order.state.changed is
// documented in docs/interfaces/service-ordering.json (the publisher's contract) and in
// docs/interfaces/service-inventory.json (the consumer's), and the REST contract names the paths
// the service serves.
func TestConsumedEventMatchesThePublishedContract(t *testing.T) {
	type doc map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	var published, consumed doc
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "service-ordering.json"), &published))
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "service-inventory.json"), &consumed))

	const evt = "evt.service.order.state.changed"
	pub, con := published[evt], consumed[evt]
	require.Contains(t, pub.Payload, "serviceOrder")
	require.Contains(t, con.Payload, "serviceOrder")
	// The publisher documents every field the consumer reads out of the serviceOrder.
	for _, key := range []string{"id", "orderId", "sagaId", "customerId", "state", "serviceOrderItem", "action", "serviceSpecification"} {
		assert.Contains(t, pub.Payload["serviceOrder"], key, "service-ordering.json documents %s", key)
		assert.Contains(t, con.Payload["serviceOrder"], key, "service-inventory.json documents %s", key)
	}
	assert.Contains(t, con.Description, "q.service.inventory")

	for _, path := range []string{"GET /tmf-api/serviceInventory/v4/service", "GET /tmf-api/serviceInventory/v4/service/{id}"} {
		_, ok := consumed[path]
		assert.True(t, ok, "service-inventory.json documents %s", path)
	}
}

// TestConsumedCancelMatchesThePublishedContract pins what the cancel consumer reads of
// evt.order.management.cancelled to Order Management's contract and to this service's.
func TestConsumedCancelMatchesThePublishedContract(t *testing.T) {
	type doc map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	var published, consumed doc
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &published))
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "service-inventory.json"), &consumed))

	const evt = "evt.order.management.cancelled"
	for _, key := range []string{"orderId", "result"} {
		assert.Contains(t, published[evt].Payload, key, "order-management.json documents %s", key)
		assert.Contains(t, consumed[evt].Payload, key, "service-inventory.json documents %s", key)
	}
	assert.Contains(t, published[evt].Description, "services/service-inventory from q.service.inventory.cancel")
	assert.Contains(t, consumed[evt].Description, "q.service.inventory.cancel")
}
