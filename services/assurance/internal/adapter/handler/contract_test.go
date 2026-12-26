package handler_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/adapter/handler"
	"tmf/services/assurance/internal/core/domain"
)

// docs/interfaces/assurance.json documents the two events the service consumes, the two it publishes
// and the REST routes, under the routing keys and paths the code uses.
func TestContractDocumentsTheEventsAndRoutes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "assurance.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	for _, key := range []string{domain.EvtServiceOrderStateChanged, domain.EvtOrderManagementHeld, domain.EvtTicketCreated, domain.EvtTicketResolved, domain.EvtTicketSLABreached} {
		doc, ok := iface[key]
		require.True(t, ok, key)
		assert.Contains(t, doc.Description, "services/assurance", key)
		assert.NotEmpty(t, doc.Payload, key)
	}
	assert.Contains(t, iface[domain.EvtTicketResolved].Payload, "troubleTicket")
	breached := iface[domain.EvtTicketSLABreached]
	assert.Contains(t, breached.Payload, "troubleTicket")
	assert.Contains(t, breached.Payload["troubleTicket"], "slaBreachDate")
	assert.Contains(t, breached.Payload["troubleTicket"], "expectedResolutionDate")
	assert.Contains(t, breached.Description, "ex.domain.assurance")
	assert.Contains(t, breached.Description, "ASSURANCE_SLA_RULES")
	assert.Contains(t, iface[domain.EvtTicketCreated].Payload["troubleTicket"], "expectedResolutionDate")
	assert.Contains(t, iface[domain.EvtOrderManagementHeld].Payload, "orderId")

	routes := map[string]bool{}
	for r := range iface["rest"].Payload {
		routes[r] = true
	}
	for _, r := range []string{
		"POST " + handler.TicketPath, "GET " + handler.TicketPath, "GET " + handler.TicketPath + "/{id}", "PATCH " + handler.TicketPath + "/{id}",
	} {
		assert.True(t, routes[r], "%s is documented", r)
	}
}
