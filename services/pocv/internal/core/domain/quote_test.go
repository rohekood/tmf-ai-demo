package domain

import (
	"encoding/json"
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
