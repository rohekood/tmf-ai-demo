package usecase

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/core/domain"
)

func repoFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "..", ".."}, parts...)...))
	require.NoError(t, err)
	return b
}

// TestConsumedEventMatchesThePublishedContract pins what Product Inventory reads to what POCV
// publishes: every key the service consumes of evt.order.saga.status.changed is documented in
// docs/interfaces/saga.json (the publisher's contract) and in docs/interfaces/product-inventory.json
// (the consumer's), the completion status is the one the saga contract lists, and the REST
// contract names the paths the service serves.
func TestConsumedEventMatchesThePublishedContract(t *testing.T) {
	type doc map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	var published, consumed doc
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "saga.json"), &published))
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "product-inventory.json"), &consumed))

	pub := published[rabbitmq.EvtOrderSagaStatusChanged]
	con := consumed[rabbitmq.EvtOrderSagaStatusChanged]
	for _, key := range []string{"sagaId", "status", "orderId"} {
		_, inPub := pub.Payload[key]
		_, inPubOptional := pub.Payload[key+"?"]
		assert.True(t, inPub || inPubOptional, "saga.json documents %s", key)
		_, inCon := con.Payload[key]
		assert.True(t, inCon, "product-inventory.json documents %s", key)
	}
	assert.Contains(t, pub.Payload["status"], domain.SagaCompleted)
	assert.Contains(t, con.Description, "q.product.inventory")

	for _, path := range []string{"GET /tmf-api/productInventory/v4/product", "GET /tmf-api/productInventory/v4/product/{id}"} {
		_, ok := consumed[path]
		assert.True(t, ok, "product-inventory.json documents %s", path)
	}
}
