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

// TestConsumedEventsMatchThePublishedContract pins what Resource Inventory reads to what Resource
// Allocation publishes: every key the service consumes of the resource order events is documented
// in docs/interfaces/resource-allocation.json (the publisher's contract) and in
// docs/interfaces/resource-inventory.json (the consumer's), and the REST contract names the paths
// the service serves.
func TestConsumedEventsMatchThePublishedContract(t *testing.T) {
	type doc map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	var published, consumed doc
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "resource-allocation.json"), &published))
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "resource-inventory.json"), &consumed))

	for _, evt := range []string{"evt.resource.order.completed", "evt.resource.order.cancelled"} {
		pub, con := published[evt], consumed[evt]
		require.Contains(t, pub.Payload, "resourceOrder", evt)
		require.Contains(t, con.Payload, "resourceOrder", evt)
		for _, key := range []string{"id", "externalId", "orderItem", "action", "resource", "name", "resourceSpecification"} {
			assert.Contains(t, pub.Payload["resourceOrder"], key, "resource-allocation.json documents %s of %s", key, evt)
			assert.Contains(t, con.Payload["resourceOrder"], key, "resource-inventory.json documents %s of %s", key, evt)
		}
		assert.Contains(t, con.Description, "q.resource.inventory", evt)
	}

	for _, path := range []string{"GET /tmf-api/resourceInventoryManagement/v4/resource", "GET /tmf-api/resourceInventoryManagement/v4/resource/{id}"} {
		_, ok := consumed[path]
		assert.True(t, ok, "resource-inventory.json documents %s", path)
	}
}
