package usecase

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/core/domain"
)

func repoFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "..", ".."}, parts...)...))
	require.NoError(t, err)
	return b
}

// TestContractsMatchWhatTheServiceReadsAndPublishes pins the consumed event to what Order
// Management publishes (docs/interfaces/order-management.json) and the published command to what
// the service marshals (docs/interfaces/order-decomposition.json).
func TestContractsMatchWhatTheServiceReadsAndPublishes(t *testing.T) {
	type doc map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	var published, contract doc
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &published))
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-decomposition.json"), &contract))

	pub := published[rabbitmq.EvtOrderManagementCompleted]
	con := contract[rabbitmq.EvtOrderManagementCompleted]
	for _, key := range []string{"sagaId", "orderId", "customerId", "items"} {
		_, inPub := pub.Payload[key]
		assert.True(t, inPub, "order-management.json documents %s", key)
		_, inCon := con.Payload[key]
		assert.True(t, inCon, "order-decomposition.json documents %s", key)
	}
	assert.Contains(t, con.Description, "q.order.decomposition")
	for _, key := range []string{"ProfileID", "QoS", "SiteID", "productConfig", "unmapped_items", "RFS_CPE"} {
		assert.Contains(t, con.Description, key, "the matrix and its source are documented")
	}
	for _, key := range []string{"evt.service.specification.created", "evt.service.specification.deleted"} {
		entry, ok := contract[key]
		require.True(t, ok, "order-decomposition.json documents the consumed %s", key)
		assert.Contains(t, entry.Description, "q.order.decomposition.catalog")
	}

	cmd, ok := contract[domain.TopicServiceOrderCreate]
	require.True(t, ok, "order-decomposition.json documents %s", domain.TopicServiceOrderCreate)
	catalog := domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "CFS_HSI", Type: domain.TypeCFS, LifecycleStatus: "Active", Dependencies: []string{"RFS_GPON"},
			Offerings: []string{"PO_FIBER_1G_BUNDLE"}, Characteristics: []string{"ProfileID"}},
		{ID: "RFS_GPON", Type: domain.TypeRFS, LifecycleStatus: "Active"},
	})
	d, err := domain.Decompose(domain.OrderCompletedEvent{OrderID: "o",
		Items: []byte(`[{"offeringId":"PO_FIBER_1G_BUNDLE","productConfig":{"Speed":"1000"}}]`)}, catalog, time.Now())
	require.NoError(t, err)
	raw, err := json.Marshal(d.ServiceOrder)
	require.NoError(t, err)
	var actual map[string]any
	require.NoError(t, json.Unmarshal(raw, &actual))
	for key := range actual {
		_, documented := cmd.Payload[key]
		assert.True(t, documented, "order-decomposition.json documents the command key %s", key)
	}
	assert.Len(t, cmd.Payload, len(actual), "the contract documents no key the command lacks")
	assert.Contains(t, cmd.Payload["serviceOrderItem"], "serviceCharacteristic")
	assert.Contains(t, string(raw), "serviceCharacteristic", "the command carries what the contract documents")
}
