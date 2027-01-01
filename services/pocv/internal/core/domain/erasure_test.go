package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAnonymisePayload_KeepsWhatWasSoldAndItsPriceAndDropsTheRest(t *testing.T) {
	in := `{"id":"c1","customerId":"real","status":"Active","version":2,"quoteId":"q1","totalPriceAmount":39.66,"totalPriceCurrency":"EUR",
		"cartTotalPrice":[{"priceType":"recurring"}],"note":"Main Street 1","creditReferral":{"reasons":["X"]},
		"items":[{"id":"i1","cartId":"c1","offeringId":"o1","quantity":2,"unitAmount":9.5,"currency":"EUR","price":{"amount":9.5},"itemPrice":[{"priceType":"recurring"}],
		"productConfig":{"place":"Main Street 1"},"note":"x"},"not an object"]}`
	out := AnonymisePayload([]byte(in), "erased-1")
	assert.JSONEq(t, `{"id":"c1","customerId":"erased-1","status":"Active","version":2,"quoteId":"q1","totalPriceAmount":39.66,"totalPriceCurrency":"EUR",
		"cartTotalPrice":[{"priceType":"recurring"}],
		"items":[{"id":"i1","cartId":"c1","offeringId":"o1","quantity":2,"unitAmount":9.5,"currency":"EUR","price":{"amount":9.5},"itemPrice":[{"priceType":"recurring"}]}]}`, string(out))
}

func TestAnonymisePayload_WithoutItemsOrNotAnObjectKeepsNoneOfIt(t *testing.T) {
	assert.JSONEq(t, `{"customerId":"erased-1","id":"c"}`, string(AnonymisePayload([]byte(`{"id":"c","items":"nope"}`), "erased-1")))
	assert.JSONEq(t, `{}`, string(AnonymisePayload([]byte(`[1]`), "erased-1")))
	assert.JSONEq(t, `{}`, string(AnonymisePayload(nil, "erased-1")))
}

func TestAnonymiseHistory_KeepsTheTrailAndDropsTheDetail(t *testing.T) {
	in := `[{"at":"t","event":"payment-failed","reason":"PAYMENT_FAILED","declineReason":"Limit","orderId":"o","ref":"r","decision":"approved","detail":{"reasons":["ARREARS"]},"x":1}]`
	assert.JSONEq(t, `[{"at":"t","event":"payment-failed","reason":"PAYMENT_FAILED","declineReason":"Limit","orderId":"o","ref":"r","decision":"approved"}]`, string(AnonymiseHistory([]byte(in))))
	assert.Nil(t, AnonymiseHistory(nil), "no history stays none")
	assert.JSONEq(t, `[]`, string(AnonymiseHistory([]byte(`{"not":"an array"}`))))
}
