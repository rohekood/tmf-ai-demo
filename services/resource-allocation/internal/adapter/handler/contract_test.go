package handler_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/adapter/handler"
	"tmf/services/resource-allocation/internal/core/domain"
)

// docs/interfaces/resource-allocation.json documents the two commands the service consumes, the
// three events it publishes and the REST routes, under the routing keys and paths the code uses.
func TestContractDocumentsTheCommandsEventsAndRoutes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "resource-allocation.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	for _, key := range []string{
		domain.CmdResourceOrderCreate, domain.CmdResourceOrderCancel,
		domain.EvtResourceOrderCompleted, domain.EvtResourceOrderFailed, domain.EvtResourceOrderCancelled,
	} {
		doc, ok := iface[key]
		require.True(t, ok, key)
		assert.Contains(t, doc.Description, "services/resource-allocation", key)
		assert.NotEmpty(t, doc.Payload, key)
	}
	assert.Contains(t, iface[domain.CmdResourceOrderCreate].Payload, "externalId")
	assert.Contains(t, iface[domain.CmdResourceOrderCreate].Payload, "orderItem")
	assert.Contains(t, iface[domain.CmdResourceOrderCancel].Payload, "resourceOrder")

	rest := iface["rest"].Payload
	routes := map[string]bool{}
	for r := range rest {
		routes[r] = true
	}
	for _, r := range []string{
		"POST " + handler.OrderPath, "GET " + handler.OrderPath, "GET " + handler.OrderPath + "/{id}",
		"POST " + handler.CancelPath, "GET " + handler.SpecificationPath, "GET " + handler.PoolPath,
		"GET " + handler.PoolPath + "/{id}/resource", "POST " + handler.PoolPath + "/{id}/resource",
		"POST " + handler.PoolPath + "/{id}/resource/{resourceId}/retire",
	} {
		assert.True(t, routes[r], "%s is documented", r)
	}
}
