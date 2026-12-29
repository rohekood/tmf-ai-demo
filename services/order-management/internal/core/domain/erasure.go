package domain

import "encoding/json"

// The keys a legal order record keeps (docs/architecture/PERSONAL_DATA.md s.3.7 and 4.6: "keep items
// and totals"). The cart document is whatever the shopping cart or the termination request sent, and
// the product configuration and the notes in it can carry the place and free text, so the record is a
// whitelist: a key that is not listed here (a new field of the cart included) is dropped on erasure,
// never copied through.
var (
	keptCartKeys = keys("id", "status", "version", "validForEnd", "CreatedAt", "UpdatedAt",
		"totalPrice", "totalPriceAmount", "totalNetAmount", "totalTaxAmount", "taxRate", "totalPriceCurrency",
		"cartTotalPrice", "terminationDate")
	keptItemKeys = keys("id", "cartId", "offeringId", "quantity", "unitPrice", "unitAmount", "currency",
		"price", "itemPrice", "action", "originalOrderId", "originalItemId")
)

func keys(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// AnonymiseCart returns the cart document of an order with the personal data removed: the customer
// link is the tombstone id, the items keep what was sold and its price (offering, quantity, prices,
// and for a termination the ids of the ended products), and every other field is dropped: the place,
// the product configuration, a note. A document that is not a JSON object becomes {}.
func AnonymiseCart(cart []byte, tombstoneID string) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(cart, &doc) != nil {
		return []byte(`{}`)
	}
	out := map[string]json.RawMessage{}
	for k, v := range doc {
		if keptCartKeys[k] {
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
		kept := map[string]json.RawMessage{}
		for k, v := range doc {
			if keptItemKeys[k] {
				kept[k] = v
			}
		}
		// The product of a termination item is {id, ...}: only the id of the ended product stays.
		if product, ok := productID(doc["product"]); ok {
			kept["product"] = product
		}
		out = append(out, kept)
	}
	b, _ := json.Marshal(out)
	return b
}

// productID returns {"id": ...} of a termination item's product (just {} when it has no string id);
// ok is false when the item has no product object.
func productID(raw json.RawMessage) (json.RawMessage, bool) {
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil {
		return nil, false
	}
	var id string
	if json.Unmarshal(p["id"], &id) != nil {
		return json.RawMessage(`{}`), true
	}
	b, _ := json.Marshal(map[string]string{"id": id})
	return b, true
}
