package usecase

import (
	"time"

	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"tmf/services/quote/internal/core/domain"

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

// TestAcceptedEventContract pins evt.quote.accepted: the documented payload keys are the ones
// AcceptedEvent marshals, the topic is the shared constant, and the document names the exchange
// and the cart version the REST response exposes.
func TestAcceptedEventContract(t *testing.T) {
	var doc map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
		Response    map[string]string `json:"response"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "quote.json"), &doc))
	assert.Equal(t, rabbitmq.EvtQuoteAccepted, domain.TopicQuoteAccepted)
	evt := doc[rabbitmq.EvtQuoteAccepted]
	assert.Contains(t, evt.Description, "ex.domain.sales")
	assert.Contains(t, evt.Description, "outbox")

	e := domain.AcceptedEvent("id", domain.Quote{ID: "q"}, time.Now())
	var got map[string]any
	require.NoError(t, json.Unmarshal(e.Payload, &got))
	assert.Len(t, got, len(evt.Payload))
	for key := range got {
		_, ok := evt.Payload[key]
		assert.True(t, ok, "quote.json documents the payload key %s", key)
	}

	_, ok := doc["POST /tmf-api/quoteManagement/v4/quote"].Response["cartVersion"]
	assert.True(t, ok, "quote.json documents cartVersion")
	updated := doc[rabbitmq.EvtCartSessionUpdated]
	assert.Contains(t, updated.Description, "q.quote.cart.updated")
	assert.Contains(t, string(repoFile(t, "services", "shopping-cart", "internal", "usecase", "manage_items.go")), "json.Marshal(cart)",
		"evt.cart.session.updated carries the whole cart, version included")
}

// The one-time fee the quote reads is what the cart publishes: the price type literal and the
// cartTotalPrice / itemPrice keys, and quote.json documents the oneTime entries. The quote module
// must not import the cart (check-modules-standalone), so the cart's shape is read from its
// published contract document, which the cart's own contract test pins to what CartItem marshals,
// and from the cart source for the keys the quote parses.
func TestOneTimeFeeMatchesTheCartContract(t *testing.T) {
	cart := string(repoFile(t, "services", "shopping-cart", "internal", "core", "domain", "cart.go"))
	for _, key := range []string{`PriceTypeOneTime   = "oneTime"`, `json:"cartTotalPrice"`,
		`"unitPrice"`, `"netAmount"`, `"taxAmount"`, `"taxRate"`, `"amount"`} {
		assert.Contains(t, cart, key, "the cart publishes %s", key)
	}
	// itemPrice is always published (the recurring entry first), never omitted: no omitempty.
	assert.Contains(t, cart, "`json:\"itemPrice\"`", "the cart publishes itemPrice")
	assert.NotContains(t, cart, `json:"itemPrice,omitempty"`, "the cart always publishes itemPrice")

	var cartDoc map[string]struct {
		Payload struct {
			Items []struct {
				ItemPrice []map[string]any `json:"itemPrice"`
			} `json:"items"`
		} `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "shopping-cart.json"), &cartDoc))
	require.Len(t, cartDoc["query.cart.get"].Payload.Items, 1)
	entries := cartDoc["query.cart.get"].Payload.Items[0].ItemPrice
	require.GreaterOrEqual(t, len(entries), 2, "the cart contract describes the recurring and the oneTime entry")
	assert.Contains(t, entries[0]["_"], "always present", "the recurring entry is always published")

	doc := string(repoFile(t, "docs", "interfaces", "quote.json"))
	assert.Contains(t, doc, "oneTime")
}
