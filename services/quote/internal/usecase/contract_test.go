package usecase

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

func repoFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "..", ".."}, parts...)...))
	require.NoError(t, err)
	return b
}

// TestConsumedEventMatchesThePublishedContract pins what Quote reads to what the cart publishes:
// every key the service consumes of evt.cart.session.priced is a json tag of the cart the shopping
// cart publishes (services/shopping-cart domain) and is documented in docs/interfaces/quote.json,
// and the REST contract names the paths the service serves.
func TestConsumedEventMatchesThePublishedContract(t *testing.T) {
	var doc map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "quote.json"), &doc))
	con := doc[rabbitmq.EvtCartSessionPriced]
	assert.Contains(t, con.Description, "q.quote.cart.priced")

	cart := string(repoFile(t, "services", "shopping-cart", "internal", "core", "domain", "cart.go"))
	for _, key := range []string{
		"id", "customerId", "version", "items", "totalPriceAmount", "totalNetAmount", "totalTaxAmount",
		"taxRate", "totalPriceCurrency",
	} {
		assert.Contains(t, cart, `json:"`+key+`"`, "the cart publishes %s", key)
		_, ok := con.Payload[key]
		assert.True(t, ok, "quote.json documents %s", key)
	}
	for _, key := range []string{"offeringId", "quantity", "unitAmount", "currency"} {
		assert.Contains(t, cart, `json:"`+key+`"`, "the cart item publishes %s", key)
	}

	for _, path := range []string{
		"POST /tmf-api/quoteManagement/v4/quote", "GET /tmf-api/quoteManagement/v4/quote",
		"GET /tmf-api/quoteManagement/v4/quote/{id}", "PATCH /tmf-api/quoteManagement/v4/quote/{id}",
	} {
		_, ok := doc[path]
		assert.True(t, ok, "quote.json documents %s", path)
	}
}
