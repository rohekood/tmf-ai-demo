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

// docs/interfaces/assurance.json documents the events the service consumes (the held and failed events of the tickets and the four of the order clock), the ones it publishes
// and the REST routes, under the routing keys and paths the code uses.
func TestContractDocumentsTheEventsAndRoutes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "assurance.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	for _, key := range []string{domain.EvtServiceOrderStateChanged, domain.EvtOrderManagementHeld, domain.EvtServiceOrderJeopardyAlertCreated, domain.EvtTicketCreated, domain.EvtTicketResolved, domain.EvtTicketSLABreached,
		domain.EvtOrderManagementCreated, domain.EvtOrderManagementReviewed, domain.EvtOrderFulfilmentChanged, domain.EvtOrderManagementCancelled, domain.EvtOrderSLABreached} {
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
	orderBreached := iface[domain.EvtOrderSLABreached]
	assert.Contains(t, orderBreached.Payload, "orderSla")
	for _, field := range []string{"orderId", "customerId", "expectedFulfilmentDate", "slaBreachDate"} {
		assert.Contains(t, orderBreached.Payload["orderSla"], field)
	}
	assert.Contains(t, orderBreached.Description, "ex.domain.assurance")
	assert.Contains(t, orderBreached.Description, "ASSURANCE_ORDER_SLA_RULES")
	assert.Contains(t, orderBreached.Description, "exactly once")
	for key, field := range map[string]string{
		domain.EvtOrderManagementCreated: "orderId", domain.EvtOrderManagementReviewed: "decision", domain.EvtOrderFulfilmentChanged: "fulfilmentState", domain.EvtOrderManagementCancelled: "result",
	} {
		assert.Contains(t, iface[key].Payload, field, key)
		assert.Contains(t, iface[key].Description, "q.assurance.order.sla", key)
	}
	assert.Contains(t, iface[domain.EvtOrderManagementCreated].Description, "query.customer.get")
	assert.Contains(t, iface[domain.EvtTicketCreated].Payload["troubleTicket"], "expectedResolutionDate")
	assert.Contains(t, iface[domain.EvtOrderManagementHeld].Payload, "orderId")
	alert := iface[domain.EvtServiceOrderJeopardyAlertCreated]
	assert.Contains(t, alert.Payload, "serviceOrderJeopardyAlert")
	assert.Contains(t, alert.Description, "q.assurance.service.alert")
	assert.Contains(t, alert.Description, "compensation:<id>")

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
