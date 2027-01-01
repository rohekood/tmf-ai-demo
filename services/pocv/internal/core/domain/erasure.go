package domain

import "encoding/json"

// The keys an anonymised saga keeps (docs/architecture/PERSONAL_DATA.md s.3.10 and 4.6). The cart
// snapshot in the payload is whatever the shopping cart or a quote handover sent, and the product
// configuration and notes in it can carry the place and free text, so the kept record is a
// whitelist: a key that is not listed here (a new field of the cart included) is dropped on
// erasure, never copied through. The history is a whitelist as well: its entries can carry the
// credit decision detail of a refused handover.
var (
	keptPayloadKeys = keys("id", "status", "version", "validForEnd", "CreatedAt", "UpdatedAt", "quoteId",
		"totalPrice", "totalPriceAmount", "totalNetAmount", "totalTaxAmount", "taxRate", "totalPriceCurrency",
		"cartTotalPrice")
	keptItemKeys = keys("id", "cartId", "offeringId", "quantity", "unitPrice", "unitAmount", "currency",
		"price", "itemPrice")
	keptHistoryKeys = keys("at", "event", "reason", "declineReason", "orderId", "ref", "decision")
)

func keys(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// AnonymisePayload returns the cart snapshot of a saga with the personal data removed: the customer
// link is the tombstone id, the items keep what was sold and its price (offering, quantity,
// prices), and every other field is dropped: the place, the product configuration, a note, the
// credit referral. A document that is not a JSON object becomes {}.
func AnonymisePayload(payload []byte, tombstoneID string) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(payload, &doc) != nil {
		return []byte(`{}`)
	}
	out := map[string]json.RawMessage{}
	for k, v := range doc {
		if keptPayloadKeys[k] {
			out[k] = v
		}
	}
	out["customerId"], _ = json.Marshal(tombstoneID)
	if items := anonymiseItems(doc["items"]); items != nil {
		out["items"] = items
	}
	// Strings and raw JSON that was valid on the way in: marshalling cannot fail.
	b, _ := json.Marshal(out)
	return b
}

func anonymiseItems(raw json.RawMessage) json.RawMessage {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	out := make([]map[string]json.RawMessage, 0, len(items))
	for _, it := range items {
		var doc map[string]json.RawMessage
		if json.Unmarshal(it, &doc) != nil {
			continue
		}
		out = append(out, pick(doc, keptItemKeys))
	}
	b, _ := json.Marshal(out)
	return b
}

// AnonymiseHistory returns the history of a saga with every entry reduced to its whitelisted keys
// (when, what, the reason and decline codes, the order id): the free detail of an entry is
// dropped. An empty history stays empty, and one that is not a JSON array of objects becomes [].
func AnonymiseHistory(history []byte) []byte {
	if len(history) == 0 {
		return nil
	}
	var entries []map[string]json.RawMessage
	if json.Unmarshal(history, &entries) != nil {
		return []byte(`[]`)
	}
	out := make([]map[string]json.RawMessage, 0, len(entries))
	for _, e := range entries {
		out = append(out, pick(e, keptHistoryKeys))
	}
	b, _ := json.Marshal(out)
	return b
}

func pick(doc map[string]json.RawMessage, keep map[string]bool) map[string]json.RawMessage {
	kept := map[string]json.RawMessage{}
	for k, v := range doc {
		if keep[k] {
			kept[k] = v
		}
	}
	return kept
}
