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
	// TaxRate is the VAT rate (a fraction) Pricing answered for the recurring UnitAmount; nil =
	// unknown (a quote accepted before the quote service carried it): never read as 0%.
	TaxRate *float64 `json:"taxRate"`
	// OneTime is the item's one-time fee (an install fee), absent without one.
	OneTime *QuoteOneTime `json:"oneTime,omitempty"`
	// PriceAlterations are the priceAlteration entries of the recurring price (the tier discount and
	// campaigns, negative duty-free amounts per unit), passed on as the quote carries them.
	PriceAlterations []QuotePriceAlteration `json:"priceAlteration,omitempty"`
}

// QuotePriceAlteration is a TMF622/TMF663 priceAlteration of the recurring price of one unit
// (docs/interfaces/shopping-cart.json); it is emitted as is, in the same JSON shape.
type QuotePriceAlteration struct {
	Name      string `json:"name"`
	PriceType string `json:"priceType"`
	Price     struct {
		DutyFreeAmount struct {
			Unit  string  `json:"unit"`
			Value float64 `json:"value"`
		} `json:"dutyFreeAmount"`
	} `json:"price"`
}

// QuoteOneTime is the one-time fee of a quote item: the net fee of one unit, the VAT rate, and
// the line's net and VAT (x quantity).
type QuoteOneTime struct {
	UnitAmount float64 `json:"unitAmount"`
	TaxRate    float64 `json:"taxRate"`
	Net        float64 `json:"netAmount"`
	Tax        float64 `json:"taxAmount"`
}

// QuoteTotals are the quote's totals: gross = net + tax.
type QuoteTotals struct {
	Net      float64 `json:"net"`
	Tax      float64 `json:"tax"`
	Gross    float64 `json:"gross"`
	TaxRate  float64 `json:"taxRate"`
	Currency string  `json:"currency"`
	// OneTime is the total of the one-time fees, absent without a fee. Gross above never includes it.
	OneTime *QuoteOneTimeTotal `json:"oneTime,omitempty"`
}

// QuoteOneTimeTotal is the one-time fee total: gross = net + tax.
type QuoteOneTimeTotal struct {
	Net     float64 `json:"net"`
	Tax     float64 `json:"tax"`
	Gross   float64 `json:"gross"`
	TaxRate float64 `json:"taxRate"`
}

// CartSnapshot renders the quote as the cart the saga works from: the keys the shopping cart
// service marshals (docs/interfaces/inventory.json for the items), so the reserve, authorize and
// order commands need no second shape. Prices are the quote's, never the live cart's; the gross
// total is what is charged. cartTotalPrice is always present, as the shopping cart serialises it:
// a recurring entry first, then a oneTime entry only when the quote has a fee; itemPrice is always
// present on an item: the recurring entry first, then a oneTime entry only on an item with a fee.
// The recurring entry carries taxRate when the quote knows it (Rating needs it, as for a cart
// checkout) and omits it otherwise, never inventing a 0% rate: Rating dead-letters such an order.
// So the order reads like the order of a cart checkout, fee or not.
// quoteId is added so Order Management keeps the origin.
func (q AcceptedQuote) CartSnapshot() map[string]any {
	items := make([]any, 0, len(q.Items))
	for _, it := range q.Items {
		currency := strings.TrimSpace(it.Currency)
		item := map[string]any{
			"id": it.ID, "cartId": q.CartID, "offeringId": it.OfferingID, "quantity": it.Quantity,
			"unitPrice": it.UnitAmount, "unitAmount": it.UnitAmount, "currency": currency,
			"productConfig": map[string]any{},
			"price":         map[string]any{"amount": it.UnitAmount, "currency": currency},
		}
		recurring := map[string]any{"priceType": "recurring", "unitPrice": it.UnitAmount, "currency": currency}
		if it.TaxRate != nil {
			recurring["taxRate"] = *it.TaxRate
		}
		if len(it.PriceAlterations) > 0 {
			recurring["priceAlteration"] = it.PriceAlterations
		}
		itemPrice := []any{recurring}
		if it.OneTime != nil {
			itemPrice = append(itemPrice, map[string]any{
				"priceType": "oneTime", "unitPrice": it.OneTime.UnitAmount, "currency": currency,
				"taxRate": it.OneTime.TaxRate, "netAmount": it.OneTime.Net, "taxAmount": it.OneTime.Tax,
			})
		}
		item["itemPrice"] = itemPrice
		items = append(items, item)
	}
	cart := map[string]any{
		"id": q.CartID, "customerId": q.CustomerID, "items": items, "status": "Active",
		"totalPrice": q.Totals.Gross, "totalPriceAmount": q.Totals.Gross, "totalNetAmount": q.Totals.Net,
		"totalTaxAmount": q.Totals.Tax, "taxRate": q.Totals.TaxRate,
		"totalPriceCurrency": strings.TrimSpace(q.Totals.Currency), "version": q.CartVersion, "quoteId": q.QuoteID,
	}
	currency := strings.TrimSpace(q.Totals.Currency)
	total := []any{map[string]any{
		"priceType": "recurring", "amount": q.Totals.Gross, "netAmount": q.Totals.Net,
		"taxAmount": q.Totals.Tax, "taxRate": q.Totals.TaxRate, "currency": currency,
	}}
	if ot := q.Totals.OneTime; ot != nil {
		total = append(total, map[string]any{
			"priceType": "oneTime", "amount": ot.Gross, "netAmount": ot.Net,
			"taxAmount": ot.Tax, "taxRate": ot.TaxRate, "currency": currency,
		})
	}
	cart["cartTotalPrice"] = total
	return cart
}
