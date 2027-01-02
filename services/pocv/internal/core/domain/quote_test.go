package domain

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAcceptedQuote_DecodesTheEventAndRendersTheCartSnapshot(t *testing.T) {
	var q AcceptedQuote
	raw := `{"quoteId":"q1","cartId":"c1","cartVersion":3,"customerId":"u1","acceptedAt":"2026-01-01T00:00:00Z",
	"validUntil":"2026-02-01T00:00:00Z","items":[{"id":"i1","offeringId":"o1","quantity":2,"unitAmount":10,"currency":"EUR "}],
	"totals":{"net":20,"tax":4.2,"gross":24.2,"taxRate":0.21,"currency":" EUR"}}`
	if err := json.Unmarshal([]byte(raw), &q); err != nil {
		t.Fatal(err)
	}
	snap := q.CartSnapshot()
	for k, want := range map[string]any{
		"id": "c1", "customerId": "u1", "status": "Active", "version": 3, "quoteId": "q1",
		"totalPriceAmount": 24.2, "totalPrice": 24.2, "totalNetAmount": 20.0, "totalTaxAmount": 4.2,
		"taxRate": 0.21, "totalPriceCurrency": "EUR",
	} {
		if snap[k] != want {
			t.Errorf("%s = %v, want %v", k, snap[k], want)
		}
	}
	items := snap["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %v", items)
	}
	it := items[0].(map[string]any)
	if it["offeringId"] != "o1" || it["quantity"] != 2 || it["cartId"] != "c1" || it["unitAmount"] != 10.0 || it["unitPrice"] != 10.0 || it["currency"] != "EUR" {
		t.Errorf("item = %v", it)
	}
	if p := it["price"].(map[string]any); p["amount"] != 10.0 || p["currency"] != "EUR" {
		t.Errorf("item price = %v", p)
	}
}

func TestAcceptedQuote_NoItemsRendersAnEmptyArray(t *testing.T) {
	b, _ := json.Marshal(AcceptedQuote{}.CartSnapshot())
	var got struct {
		Items []any `json:"items"`
	}
	_ = json.Unmarshal(b, &got)
	if got.Items == nil || len(got.Items) != 0 {
		t.Errorf("items = %s, want []", b)
	}
}

const feeQuoteEvent = `{"quoteId":"q1","cartId":"c1","cartVersion":3,"customerId":"u1",
"items":[
 {"id":"i1","offeringId":"o1","quantity":2,"unitAmount":50,"currency":"EUR","taxRate":0.2,"oneTime":{"unitAmount":99,"taxRate":0.2,"netAmount":198,"taxAmount":39.6}},
 {"id":"i2","offeringId":"o2","quantity":1,"unitAmount":10,"currency":"EUR"},
 {"id":"i3","offeringId":"o3","quantity":1,"unitAmount":10,"currency":"EUR","taxRate":0}],
"totals":{"net":110,"tax":22,"gross":132,"taxRate":0.2,"currency":"EUR","oneTime":{"net":198,"tax":39.6,"gross":237.6,"taxRate":0.2}}}`

// The fee reaches the snapshot in the shapes the shopping cart serialises, so the order created
// from a quote reads like the order of a cart checkout.
func TestAcceptedQuote_TheOneTimeFeeBecomesTheCartsOneTimePrices(t *testing.T) {
	var q AcceptedQuote
	if err := json.Unmarshal([]byte(feeQuoteEvent), &q); err != nil {
		t.Fatal(err)
	}
	snap := q.CartSnapshot()

	if snap["totalPriceAmount"] != 132.0 {
		t.Errorf("flat total = %v, want the recurring gross", snap["totalPriceAmount"])
	}
	wantTotal := []any{
		map[string]any{"priceType": "recurring", "amount": 132.0, "netAmount": 110.0, "taxAmount": 22.0, "taxRate": 0.2, "currency": "EUR"},
		map[string]any{"priceType": "oneTime", "amount": 237.6, "netAmount": 198.0, "taxAmount": 39.6, "taxRate": 0.2, "currency": "EUR"},
	}
	if !reflect.DeepEqual(snap["cartTotalPrice"], wantTotal) {
		t.Errorf("cartTotalPrice = %v, want %v", snap["cartTotalPrice"], wantTotal)
	}
	items := snap["items"].([]any)
	wantItem := []any{
		map[string]any{"priceType": "recurring", "unitPrice": 50.0, "currency": "EUR", "taxRate": 0.2},
		map[string]any{"priceType": "oneTime", "unitPrice": 99.0, "currency": "EUR", "taxRate": 0.2, "netAmount": 198.0, "taxAmount": 39.6},
	}
	if got := items[0].(map[string]any)["itemPrice"]; !reflect.DeepEqual(got, wantItem) {
		t.Errorf("itemPrice = %v, want %v", got, wantItem)
	}
	wantPlain := []any{map[string]any{"priceType": "recurring", "unitPrice": 10.0, "currency": "EUR"}}
	if got := items[1].(map[string]any)["itemPrice"]; !reflect.DeepEqual(got, wantPlain) {
		t.Errorf("itemPrice of the item without a fee = %v, want %v", got, wantPlain)
	}
	// A real 0% rate is carried as 0; an unknown rate (i2 above) is omitted, never invented as 0.
	want0 := []any{map[string]any{"priceType": "recurring", "unitPrice": 10.0, "currency": "EUR", "taxRate": 0.0}}
	if got := items[2].(map[string]any)["itemPrice"]; !reflect.DeepEqual(got, want0) {
		t.Errorf("itemPrice of the 0%% item = %v, want %v", got, want0)
	}
}

// A quote without a fee still carries cartTotalPrice, a single recurring entry as the shopping
// cart serialises it, so the order reads the same as a no-fee cart checkout; itemPrice is the
// recurring entry alone.
func TestAcceptedQuote_WithoutAFeeTheSnapshotHasOnlyARecurringTotal(t *testing.T) {
	q := AcceptedQuote{CartID: "c1", Items: []QuoteItem{{ID: "i1", OfferingID: "o1", Quantity: 1, UnitAmount: 10, Currency: "EUR"}},
		Totals: QuoteTotals{Net: 10, Tax: 2, Gross: 12, TaxRate: 0.2, Currency: " EUR "}}
	snap := q.CartSnapshot()
	want := []any{
		map[string]any{"priceType": "recurring", "amount": 12.0, "netAmount": 10.0, "taxAmount": 2.0, "taxRate": 0.2, "currency": "EUR"},
	}
	if !reflect.DeepEqual(snap["cartTotalPrice"], want) {
		t.Errorf("cartTotalPrice = %v, want %v", snap["cartTotalPrice"], want)
	}
	wantItem := []any{map[string]any{"priceType": "recurring", "unitPrice": 10.0, "currency": "EUR"}}
	if got := snap["items"].([]any)[0].(map[string]any)["itemPrice"]; !reflect.DeepEqual(got, wantItem) {
		t.Errorf("itemPrice = %v, want %v", got, wantItem)
	}
}

// A quote's priceAlteration becomes the priceAlteration of the recurring itemPrice entry of the
// snapshot, so the order reads like the order of a cart checkout; an undiscounted item has none.
func TestAcceptedQuote_CartSnapshotCarriesPriceAlterationOnTheRecurringEntry(t *testing.T) {
	var q AcceptedQuote
	raw := `{"quoteId":"q1","cartId":"c1","items":[
		{"id":"i1","offeringId":"o1","quantity":2,"unitAmount":35,"currency":"EUR","taxRate":0.24,"priceAlteration":[
			{"name":"Summer","priceType":"recurring","price":{"dutyFreeAmount":{"unit":"EUR","value":-1.01}}}]},
		{"id":"i2","offeringId":"o2","quantity":1,"unitAmount":5,"currency":"EUR"}]}`
	if err := json.Unmarshal([]byte(raw), &q); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(q.CartSnapshot()["items"])
	if err != nil {
		t.Fatal(err)
	}
	var items []struct {
		ItemPrice []map[string]any `json:"itemPrice"`
	}
	if err := json.Unmarshal(b, &items); err != nil {
		t.Fatal(err)
	}
	want := []any{map[string]any{"name": "Summer", "priceType": "recurring",
		"price": map[string]any{"dutyFreeAmount": map[string]any{"unit": "EUR", "value": -1.01}}}}
	if !reflect.DeepEqual(items[0].ItemPrice[0]["priceAlteration"], want) {
		t.Errorf("priceAlteration = %v, want %v", items[0].ItemPrice[0]["priceAlteration"], want)
	}
	if _, ok := items[1].ItemPrice[0]["priceAlteration"]; ok {
		t.Errorf("an undiscounted item has no priceAlteration: %v", items[1].ItemPrice[0])
	}
}
