package domain

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The contract lists every failureReason a bill's collection can carry, the reasons of a skipped
// collection included (and says that state skipped carries them).
func TestTheInterfaceDocumentListsEveryFailureReason(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "billing-invoicing.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Response json.RawMessage `json:"response"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))
	doc := string(iface["GET /tmf-api/customerBillManagement/v4/customerBill"].Response)
	require.NotEmpty(t, doc)
	for _, reason := range []string{CollectNoPaymentMethod, CollectRejected, CollectUnavailable,
		CollectNoConsent, CollectConsentWithdrawn, CollectConsentAfterBill, CollectPredates} {
		assert.Contains(t, doc, reason, "the contract names the failureReason")
	}
	assert.Contains(t, doc, "on state skipped", "and says which state carries the skipped reasons")
}
