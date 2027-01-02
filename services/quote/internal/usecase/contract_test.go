package usecase

import (
	"time"

	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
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
	src := repoFile(t, "services", "shopping-cart", "internal", "core", "domain", "cart.go")
	file, err := parser.ParseFile(token.NewFileSet(), "cart.go", src, 0)
	require.NoError(t, err)

	// The price type literal and the json tags are read from the parsed source, so neither gofmt
	// alignment nor a comment can fake or break them.
	consts := map[string]string{}
	tags := map[string]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.ValueSpec:
			for i, name := range v.Names {
				if i >= len(v.Values) {
					continue
				}
				if lit, ok := v.Values[i].(*ast.BasicLit); ok {
					if val, err := strconv.Unquote(lit.Value); err == nil {
						consts[name.Name] = val
					}
				}
			}
		case *ast.Field:
			if v.Tag != nil && len(v.Names) == 1 {
				tag, err := strconv.Unquote(v.Tag.Value)
				require.NoError(t, err)
				tags[v.Names[0].Name] = tag
			}
		}
		return true
	})
	assert.Equal(t, "oneTime", consts["PriceTypeOneTime"], "the cart's one-time price type")
	assert.Equal(t, "cartTotalPrice", reflect.StructTag(tags["CartTotalPrice"]).Get("json"))
	// itemPrice is always published (the recurring entry first), never omitted: no omitempty.
	itemTag, ok := reflect.StructTag(tags["ItemPrice"]).Lookup("json")
	require.True(t, ok, "the cart's ItemPrice field has a json tag")
	assert.Equal(t, "itemPrice", itemTag, "the cart always publishes itemPrice (no omitempty)")

	cart := string(src)
	for _, key := range []string{`"unitPrice"`, `"netAmount"`, `"taxAmount"`, `"taxRate"`, `"amount"`} {
		assert.Contains(t, cart, key, "the cart publishes %s", key)
	}

	var cartDoc map[string]struct {
		Payload struct {
			Items []struct {
				ItemPrice []map[string]any `json:"itemPrice"`
			} `json:"items"`
		} `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "shopping-cart.json"), &cartDoc))
	items := cartDoc["query.cart.get"].Payload.Items
	require.NotEmpty(t, items)
	// The recurring entry is on every item; the oneTime entry only on items that have a fee.
	withFee := 0
	for i, item := range items {
		require.NotEmpty(t, item.ItemPrice, "item %d: itemPrice is a non-empty list", i)
		assert.Contains(t, item.ItemPrice[0]["priceType"], "recurring", "item %d: the recurring entry is first", i)
		if len(item.ItemPrice) > 1 {
			withFee++
			assert.Contains(t, item.ItemPrice[1]["priceType"], "oneTime", "item %d: the oneTime entry follows", i)
		}
	}
	assert.Positive(t, withFee, "at least one example item carries a oneTime entry")

	doc := string(repoFile(t, "docs", "interfaces", "quote.json"))
	assert.Contains(t, doc, "oneTime")
}

// The per-item VAT rate: the quote reads it from the recurring itemPrice entry the cart publishes
// (a pointer there, so an unknown rate is omitted), carries it as items[].taxRate on
// evt.quote.accepted, and quote.json documents both. Every key of an accepted item is documented.
func TestRecurringTaxRateMatchesTheContracts(t *testing.T) {
	cart := string(repoFile(t, "services", "shopping-cart", "internal", "core", "domain", "cart.go"))
	assert.Contains(t, cart, `recurring["taxRate"] = *c.TaxRate`, "the cart puts the item's rate on the recurring entry")

	var doc map[string]struct {
		Payload map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "quote.json"), &doc))
	priced := doc[rabbitmq.EvtCartSessionPriced].Payload["items[].itemPrice"]
	assert.Contains(t, priced, "recurring, unitPrice, currency, taxRate?")

	rate := 0.2
	e := domain.AcceptedEvent("id", domain.Quote{Items: []domain.Item{{ID: "i", TaxRate: &rate,
		OneTime: &domain.OneTimeFee{}}}}, time.Now())
	var got struct {
		Items []map[string]any `json:"items"`
	}
	require.NoError(t, json.Unmarshal(e.Payload, &got))
	documented := doc[rabbitmq.EvtQuoteAccepted].Payload["items"]
	require.Len(t, got.Items, 1)
	for key := range got.Items[0] {
		assert.Contains(t, documented, key, "quote.json documents the accepted item key %s", key)
	}
	assert.Contains(t, documented, "taxRate? (VAT rate")
}

// The priceAlteration the quote reads is what the cart publishes: the key on the recurring
// itemPrice entry, and shopping-cart.json, quote.json document it (as the accepted item's key too).
func TestPriceAlterationMatchesTheCartContract(t *testing.T) {
	cart := string(repoFile(t, "services", "shopping-cart", "internal", "core", "domain", "cart.go"))
	assert.Contains(t, cart, `recurring["priceAlteration"] = c.PriceAlterations`, "the cart puts the alterations on the recurring entry")
	assert.Contains(t, string(repoFile(t, "docs", "interfaces", "shopping-cart.json")), `"priceAlteration?"`)

	quoteDoc := string(repoFile(t, "docs", "interfaces", "quote.json"))
	assert.Contains(t, quoteDoc, "priceAlteration? [{name, priceType: recurring", "the priced event's itemPrice")
	assert.Contains(t, quoteDoc, "priceAlteration? (the cart's priceAlteration", "the accepted item's key")
	assert.Contains(t, quoteDoc, "TMF648 QuotePrice", "the quoteItemPrice entry")
}
