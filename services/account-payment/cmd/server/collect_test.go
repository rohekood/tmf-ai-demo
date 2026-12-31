package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
)

// The collection of a bill over the real service and database: the bill is charged once however
// often and however concurrently it is asked (eight callers, as eight replicas would), with the
// method the customer paid its checkout with, and only a token with the scope may ask.
func TestRun_BillCollectionChargesEachBillOnceEndToEnd(t *testing.T) {
	port := boundPort(t)
	dbURL := newDatabase(t, "collect")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + port()

	const accounts = "/tmf-api/accountManagement/v4/billingAccount"
	const payments = "/tmf-api/paymentManagement/v4/payment"
	const collection = "/tmf-api/paymentManagement/v4/billCollection"
	customer, billID := uuid.NewString(), uuid.NewString()
	collectBody := func(bill, value string) string {
		return `{"customerId":"` + customer + `","bill":{"id":"` + bill + `"},"amount":{"unit":"EUR","value":"` + value + `"}}`
	}
	service := testIssuer.Token(apiauthtest.Claims{Sub: "billing-invoicing", Scopes: []string{"payment:collect:any"}})

	code, _, acc := call(t, http.MethodPost, base+accounts, `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	accountID := acc["id"].(string)

	// Without a token, or with another scope, nothing happens (not even a lookup of the account).
	code, _, _ = callAs(t, "", http.MethodPost, base+collection, collectBody(billID, "36.30"))
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _, _ = callAs(t, testIssuer.Token(apiauthtest.Claims{Sub: "nosy", Scopes: []string{"payment:refund:any"}}), http.MethodPost, base+collection, collectBody(billID, "36.30"))
	assert.Equal(t, http.StatusForbidden, code)

	// No method on file yet: a definite answer, nothing charged.
	code, _, body := callAs(t, service, http.MethodPost, base+collection, collectBody(billID, "36.30"))
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "noPaymentMethod", body["code"])

	// The customer pays its checkout with a method; that is the method on file.
	code, _, _ = call(t, http.MethodPost, base+payments,
		`{"amount":{"unit":"EUR","value":19.99},"account":{"id":"`+accountID+`"},"paymentMethod":{"id":"tok_mock_visa_4242_abcd1234"}}`,
		"Idempotency-Key", "saga-1")
	require.Equal(t, http.StatusCreated, code)

	var wg sync.WaitGroup
	var mu sync.Mutex
	fresh, replayed := 0, 0
	ids := map[string]bool{}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, hdr, p := callAs(t, service, http.MethodPost, base+collection, collectBody(billID, "36.30"))
			if !assert.Contains(t, []int{http.StatusOK, http.StatusCreated}, code) {
				return
			}
			assert.Equal(t, "done", p["status"])
			assert.Equal(t, "tok_mock_visa_4242_abcd1234", p["paymentMethod"].(map[string]any)["id"])
			mu.Lock()
			defer mu.Unlock()
			ids[p["id"].(string)] = true
			if hdr.Get("Idempotent-Replayed") == "true" {
				replayed++
			} else {
				fresh++
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, fresh, "one call charged the bill")
	assert.Equal(t, 7, replayed)
	assert.Len(t, ids, 1)

	// The account holds the checkout payment and that one bill payment: charged once, and naming the bill.
	resp, err := http.Get(base + payments + "?account.id=" + accountID)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var list []map[string]any
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&list))
	require.Len(t, list, 2)
	billPayments := 0
	for _, p := range list {
		if items, ok := p["paymentItem"].([]any); ok && items[0].(map[string]any)["item"].(map[string]any)["id"] == billID {
			billPayments++
		}
	}
	assert.Equal(t, 1, billPayments)

	// Another amount for the same bill is refused, not charged.
	code, _, body = callAs(t, service, http.MethodPost, base+collection, collectBody(billID, "36.31"))
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "idempotencyKeyReused", body["code"])
	// A bill of a customer without an account.
	code, _, body = callAs(t, service, http.MethodPost, base+collection, `{"customerId":"nobody","bill":{"id":"`+uuid.NewString()+`"},"amount":{"unit":"EUR","value":"1"}}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "unknownAccount", body["code"])
}
