package domain

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// pocv forwards the cart's items in cmd.inventory.resource.reserve, whose item shape
// docs/interfaces/inventory.json documents. A CartItem that gains, loses or renames a field must
// fail here, not at an inventory provider written to that contract.
func TestCartItemJSONMatchesInventoryReserveContract(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/interfaces/inventory.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]struct {
		Payload struct {
			Items []map[string]any `json:"items"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	items := doc["cmd.inventory.resource.reserve"].Payload.Items
	if len(items) != 1 {
		t.Fatalf("contract must describe the item shape once, got %v", items)
	}

	body, err := json.Marshal(CartItem{ID: "i", CartID: "c", OfferingID: "o", Quantity: 1, UnitAmount: 5, Currency: "EUR"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	// A contract key written "name?" is optional (the oneTime-only keys of an itemPrice entry).
	keys := func(m map[string]any) []string {
		var k []string
		for key := range m {
			k = append(k, strings.TrimSuffix(key, "?"))
		}
		sort.Strings(k)
		return k
	}
	if !reflect.DeepEqual(keys(got), keys(items[0])) {
		t.Errorf("CartItem JSON keys %v differ from the contract's %v", keys(got), keys(items[0]))
	}
	contractEntry := items[0]["itemPrice"].([]any)[0].(map[string]any)
	required := func(m map[string]any) []string {
		var k []string
		for key := range m {
			if !strings.HasSuffix(key, "?") {
				k = append(k, key)
			}
		}
		sort.Strings(k)
		return k
	}
	// The item without a fee has the recurring entry alone: exactly the contract's required keys.
	recurring := got["itemPrice"].([]any)
	if len(recurring) != 1 || !reflect.DeepEqual(keys(recurring[0].(map[string]any)), required(contractEntry)) {
		t.Errorf("itemPrice of an item without a fee = %v, want one entry with keys %v", recurring, required(contractEntry))
	}
	// The item with a fee adds the oneTime entry: every contract key, optional ones included.
	feeBody, err := json.Marshal(CartItem{ID: "i", UnitAmount: 5, Currency: "EUR", OneTimeUnitAmount: 9})
	if err != nil {
		t.Fatal(err)
	}
	var fee map[string]any
	if err := json.Unmarshal(feeBody, &fee); err != nil {
		t.Fatal(err)
	}
	withFee := fee["itemPrice"].([]any)
	if len(withFee) != 2 || !reflect.DeepEqual(keys(withFee[1].(map[string]any)), keys(contractEntry)) {
		t.Errorf("itemPrice of an item with a fee = %v, want a oneTime entry with keys %v", withFee, keys(contractEntry))
	}
	price, _ := got["price"].(map[string]any)
	contractPrice, _ := items[0]["price"].(map[string]any)
	if !reflect.DeepEqual(keys(price), keys(contractPrice)) {
		t.Errorf("CartItem price keys %v differ from the contract's %v", keys(price), keys(contractPrice))
	}
}
