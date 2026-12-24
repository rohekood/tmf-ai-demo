package domain

import "strings"

// AcceptedQuote is the part of evt.quote.accepted (docs/interfaces/quote.json) an order is
// started from: the quote's snapshot of a priced cart. The quote service's id is the idempotency
// key of the handover (the saga adopts it as its own id).
type AcceptedQuote struct {
	QuoteID     string      `json:"quoteId"`
	CartID      string      `json:"cartId"`
	CartVersion int         `json:"cartVersion"`
	CustomerID  string      `json:"customerId"`
	Items       []QuoteItem `json:"items"`
	Totals      QuoteTotals `json:"totals"`
}

// QuoteItem is one priced line of the quote.
type QuoteItem struct {
	ID         string  `json:"id"`
	OfferingID string  `json:"offeringId"`
	Quantity   int     `json:"quantity"`
	UnitAmount float64 `json:"unitAmount"`
	Currency   string  `json:"currency"`
}

// QuoteTotals are the quote's totals: gross = net + tax.
type QuoteTotals struct {
	Net      float64 `json:"net"`
	Tax      float64 `json:"tax"`
	Gross    float64 `json:"gross"`
	TaxRate  float64 `json:"taxRate"`
	Currency string  `json:"currency"`
}

// CartSnapshot renders the quote as the cart the saga works from: the keys the shopping cart
// service marshals (docs/interfaces/inventory.json for the items), so the reserve, authorize and
// order commands need no second shape. Prices are the quote's, never the live cart's; the gross
// total is what is charged. quoteId is added so Order Management keeps the origin.
func (q AcceptedQuote) CartSnapshot() map[string]any {
	items := make([]any, 0, len(q.Items))
	for _, it := range q.Items {
		currency := strings.TrimSpace(it.Currency)
		items = append(items, map[string]any{
			"id": it.ID, "cartId": q.CartID, "offeringId": it.OfferingID, "quantity": it.Quantity,
			"unitPrice": it.UnitAmount, "unitAmount": it.UnitAmount, "currency": currency,
			"productConfig": map[string]any{},
			"price":         map[string]any{"amount": it.UnitAmount, "currency": currency},
		})
	}
	return map[string]any{
		"id": q.CartID, "customerId": q.CustomerID, "items": items, "status": "Active",
		"totalPrice": q.Totals.Gross, "totalPriceAmount": q.Totals.Gross, "totalNetAmount": q.Totals.Net,
		"totalTaxAmount": q.Totals.Tax, "taxRate": q.Totals.TaxRate,
		"totalPriceCurrency": strings.TrimSpace(q.Totals.Currency), "version": q.CartVersion, "quoteId": q.QuoteID,
	}
}
