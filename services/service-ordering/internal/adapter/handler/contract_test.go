package handler_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/handler"
	"tmf/services/service-ordering/internal/core/domain"
)

// docs/interfaces/service-ordering.json documents the command the service consumes, the event it
// publishes and the REST routes, under the routing keys and paths the code uses.
func TestContractDocumentsTheCommandEventAndRoutes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "service-ordering.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	for _, key := range []string{domain.CmdServiceOrderCreate, domain.EvtServiceOrderStateChanged, domain.EvtServiceOrderJeopardyAlert} {
		doc, ok := iface[key]
		require.True(t, ok, key)
		assert.Contains(t, doc.Description, "services/service-ordering", key)
		assert.NotEmpty(t, doc.Payload, key)
	}
	assert.Contains(t, iface[domain.CmdServiceOrderCreate].Payload, "externalId")
	assert.Contains(t, iface[domain.CmdServiceOrderCreate].Payload, "serviceOrderItem")
	assert.Contains(t, iface[domain.EvtServiceOrderStateChanged].Payload, "serviceOrder")
	alert := iface[domain.EvtServiceOrderJeopardyAlert]
	assert.Contains(t, alert.Payload, "serviceOrderJeopardyAlert")
	for _, field := range []string{"jeopardyType", "serviceOrder: ServiceOrderRef", "@referredType"} {
		assert.Contains(t, alert.Payload["serviceOrderJeopardyAlert"], field)
	}
	assert.NotContains(t, alert.Payload["serviceOrderJeopardyAlert"], "alertType")
	assert.NotContains(t, alert.Payload["serviceOrderJeopardyAlert"], "serviceOrderId")
	for _, word := range []string{"ex.domain.service", "not mandatory", "at-least-once", "idempotent on serviceOrderJeopardyAlert.id"} {
		assert.Contains(t, alert.Description, word)
	}

	routes := map[string]bool{}
	for r := range iface["rest"].Payload {
		routes[r] = true
	}
	for _, r := range []string{
		"POST " + handler.OrderPath, "GET " + handler.OrderPath, "GET " + handler.OrderPath + "/{id}",
		"PATCH " + handler.OrderPath + "/{id}", "POST " + handler.CancelPath,
	} {
		assert.True(t, routes[r], "%s is documented", r)
	}
}
