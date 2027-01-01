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

// evt.bill.issued is documented in docs/interfaces/billing-invoicing.json with every field this
// service reads, and this service is named as its consumer.
func TestBillIssuedEventIsDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "billing-invoicing.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	doc, ok := iface[rabbitmq.EvtBillIssued]
	require.True(t, ok)
	for _, f := range []string{"billId", "customerId", "period", "currency", "gross", "amountDue", "billDate"} {
		assert.Contains(t, doc.Payload, f, "documents %s", f)
	}
	assert.Contains(t, doc.Payload, "creditBalance", "documents the field of an event this service ignores but must accept")
	assert.Contains(t, doc.Description, "services/customer-engagement", "names its consumer")
	assert.Contains(t, doc.Description, "services/billing-invoicing", "names its publisher")
}

// The appointment events are those services/appointment documents (its architecture doc, s.4), with
// the fields this service reads.
func TestAppointmentEventsAreDocumented(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "appointment", "docs", "ARCHITECTURE.md"))
	require.NoError(t, err)
	doc := string(raw)
	booked := lineWith(t, doc, "| `evt.appointment.booked` |")
	for _, f := range []string{"id", "startDateTime", "endDateTime", "customerId", "productOrderId"} {
		assert.Contains(t, booked, f, "evt.appointment.booked documents %s", f)
	}
	assert.Contains(t, lineWith(t, doc, "| `evt.workorder.completed` |"), "state: completed")
	for _, f := range []string{"appointmentId", "productOrderId"} {
		assert.Contains(t, lineWith(t, doc, "| `evt.workorder.created` |"), f, "the work order body documents %s", f)
	}
}

func lineWith(t *testing.T, doc, marker string) string {
	t.Helper()
	for _, l := range strings.Split(doc, "\n") {
		if strings.HasPrefix(l, marker) {
			return l
		}
	}
	require.Failf(t, "row not found", "%s", marker)
	return ""
}
