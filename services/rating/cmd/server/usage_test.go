package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const usagePath = "/tmf-api/usageManagement/v4/usage"

func TestUsagePricer_Configuration(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	p, err := usagePricer(env(nil))
	require.NoError(t, err)
	assert.Nil(t, p, "without PRICING_URL usage is refused (and the interface is really nil)")

	full := map[string]string{
		"PRICING_URL": "http://pricing:8080", "AUTH_TOKEN_URL": "http://issuer/token", "AUTH_AUDIENCE": "aud",
		"PRICING_CLIENT_ID": "rating",
	}
	p, err = usagePricer(env(full))
	require.NoError(t, err)
	assert.NotNil(t, p)

	for _, missing := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "PRICING_CLIENT_ID"} {
		cfg := map[string]string{}
		for k, v := range full {
			if k != missing {
				cfg[k] = v
			}
		}
		_, err = usagePricer(env(cfg))
		assert.ErrorContains(t, err, missing)
	}

	bad := map[string]string{}
	for k, v := range full {
		bad[k] = v
	}
	bad["PRICING_URL"] = "pricing:8080"
	_, err = usagePricer(env(bad))
	assert.ErrorContains(t, err, "absolute http or https URL")
}

func TestOrderSource_Configuration(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	o, err := orderSource(env(nil))
	require.NoError(t, err)
	assert.Nil(t, o, "without ORDER_MANAGEMENT_URL rating by hand is refused (and the interface is really nil)")

	full := map[string]string{
		"ORDER_MANAGEMENT_URL": "http://order-management:8080", "AUTH_TOKEN_URL": "http://issuer/token", "AUTH_AUDIENCE": "aud",
		"ORDER_MANAGEMENT_CLIENT_ID": "rating",
	}
	o, err = orderSource(env(full))
	require.NoError(t, err)
	assert.NotNil(t, o)

	for _, missing := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "ORDER_MANAGEMENT_CLIENT_ID"} {
		cfg := map[string]string{}
		for k, v := range full {
			if k != missing {
				cfg[k] = v
			}
		}
		_, err = orderSource(env(cfg))
		assert.ErrorContains(t, err, missing)
	}

	full["ORDER_MANAGEMENT_URL"] = "order-management:8080"
	_, err = orderSource(env(full))
	assert.ErrorContains(t, err, "absolute http or https URL")
}

func TestRun_RefusesToStartWithAnUnusableOrderManagementConfiguration(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": testDBURL, "ORDER_MANAGEMENT_URL": "http://om"}))
	assert.ErrorContains(t, err, "AUTH_TOKEN_URL")
}

func TestRun_RefusesToStartWithAnUnusablePricingConfiguration(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": testDBURL, "PRICING_URL": "http://pricing"}))
	assert.ErrorContains(t, err, "AUTH_TOKEN_URL")
}

// The whole flow: a usage source posts a record, Rating asks Pricing (with its own client-credentials
// token), stores the answer once, and a redelivery adds nothing and does not ask Pricing again.
func TestRun_RatesUsageOnceAndARedeliveryAddsNothing(t *testing.T) {
	var priced atomic.Int64
	var lastAuth atomic.Value
	pricing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		priced.Add(1)
		lastAuth.Store(r.Header.Get("Authorization"))
		var q map[string]any
		_ = json.NewDecoder(r.Body).Decode(&q)
		switch q["usageType"] {
		case "voice":
			http.NotFound(w, r)
		case "free":
			_, _ = io.WriteString(w, `{"currency":"EUR","netAmount":0,"taxAmount":0}`)
		case "broken":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			// 1500 units at 0.0083 EUR, 20% VAT: Pricing did the arithmetic.
			_, _ = io.WriteString(w, `{"currency":"EUR","netAmount":12.45,"taxAmount":2.49,"taxRate":0.2}`)
		}
	}))
	defer pricing.Close()
	// Account Payment names each customer's account "acc-<customer>".
	accountPayment := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"id":"acc-`+r.URL.Query().Get("relatedParty.id")+`"}]`)
	}))
	defer accountPayment.Close()

	dbURL := newDatabase(t, "rating_usage")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{
			"DB_URL": dbURL, "HTTP_PORT": testProbePort, "PRICING_URL": pricing.URL, "ACCOUNT_PAYMENT_URL": accountPayment.URL,
			"AUTH_TOKEN_URL": strings.TrimRight(testIssuer.URL, "/") + "/token", "PRICING_CLIENT_ID": "rating",
		}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()

	customer := "cust-" + uuid.NewString()
	body := func(id, usageType string, qty int) []byte {
		b, err := json.Marshal(map[string]any{
			"id": id, "usageDate": "2026-12-30T12:00:00Z", "usageType": usageType, "quantity": qty,
			"billingAccount": map[string]any{"id": customer}, "productOffering": map[string]any{"id": "off-1"},
		})
		require.NoError(t, err)
		return b
	}
	do := func(tok, method, path string, payload []byte) (int, []byte) {
		req, err := http.NewRequest(method, base+path, bytes.NewReader(payload))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, raw
	}
	source := token("mediation", "", "usage:write")
	id := uuid.NewString()

	code, raw := do(source, http.MethodPost, usagePath, body(id, "data", 1500))
	require.Equal(t, http.StatusCreated, code, string(raw))
	var created map[string]any
	require.NoError(t, json.Unmarshal(raw, &created))
	assert.Equal(t, "usage", created["type"])
	assert.Equal(t, map[string]any{
		"id": "acc-" + customer, "href": "/tmf-api/accountManagement/v4/billingAccount/acc-" + customer, "@referredType": "BillingAccount",
	}, created["billingAccount"], "the charge names the TMF666 account, not the customer")
	assert.Equal(t, 12.45, created["taxExcludedAmount"].(map[string]any)["value"])
	assert.Equal(t, 14.94, created["taxIncludedAmount"].(map[string]any)["value"])
	assert.EqualValues(t, 1, priced.Load())
	n, scope := testIssuer.Calls()
	assert.Positive(t, n)
	assert.Equal(t, "usage:price", scope, "Rating asks Pricing with its own token and scope")
	assert.True(t, strings.HasPrefix(lastAuth.Load().(string), "Bearer "))

	// A redelivery (and one more) answers the stored charge and does not ask Pricing again.
	for i := 0; i < 2; i++ {
		code, raw = do(source, http.MethodPost, usagePath, body(id, "data", 1500))
		require.Equal(t, http.StatusOK, code, string(raw))
		var again map[string]any
		require.NoError(t, json.Unmarshal(raw, &again))
		assert.Equal(t, created["id"], again["id"])
	}
	assert.EqualValues(t, 1, priced.Load())

	// The charge is on the customer's account, once.
	code, raw = do(operatorToken(), http.MethodGet, chargePath+"?billingAccount.id="+customer, nil)
	require.Equal(t, http.StatusOK, code)
	var listed []map[string]any
	require.NoError(t, json.Unmarshal(raw, &listed))
	assert.Len(t, listed, 1)

	// The same id with other content is refused, not replaced.
	code, _ = do(source, http.MethodPost, usagePath, body(id, "data", 1501))
	assert.Equal(t, http.StatusConflict, code)

	// No usage price, a free usage and a Pricing failure.
	code, _ = do(source, http.MethodPost, usagePath, body(uuid.NewString(), "voice", 10))
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	freeID := uuid.NewString()
	code, _ = do(source, http.MethodPost, usagePath, body(freeID, "free", 10))
	assert.Equal(t, http.StatusNoContent, code)
	asked := priced.Load()
	code, _ = do(source, http.MethodPost, usagePath, body(freeID, "free", 10))
	assert.Equal(t, http.StatusNoContent, code, "a free redelivery")
	assert.Equal(t, asked, priced.Load(), "Pricing is not asked again for a free usage")
	code, _ = do(source, http.MethodPost, usagePath, body(freeID, "free", 11))
	assert.Equal(t, http.StatusConflict, code, "a reused free id with other content")
	failing := uuid.NewString()
	code, _ = do(source, http.MethodPost, usagePath, body(failing, "broken", 10))
	assert.Equal(t, http.StatusBadGateway, code)

	code, raw = do(operatorToken(), http.MethodGet, chargePath+"?billingAccount.id="+customer, nil)
	require.Equal(t, http.StatusOK, code)
	require.NoError(t, json.Unmarshal(raw, &listed))
	assert.Len(t, listed, 1, "a refused or failed usage stores nothing, and a free one is not listed")
}

func TestRun_RefusesUsageWithoutPricing(t *testing.T) {
	dbURL := newDatabase(t, "rating_usage_off")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)

	body := `{"id":"` + uuid.NewString() + `","usageDate":"2026-12-30T12:00:00Z","usageType":"data","quantity":1,
		"billingAccount":{"id":"c"},"productOffering":{"id":"o"}}`
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+port+usagePath, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token("mediation", "", "usage:write"))
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestAccountResolver_Configuration(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	r, err := accountResolver(env(nil))
	require.NoError(t, err)
	assert.Nil(t, r, "without ACCOUNT_PAYMENT_URL charges name the customer id (and the interface is really nil)")

	r, err = accountResolver(env(map[string]string{"ACCOUNT_PAYMENT_URL": "http://account-payment:8080"}))
	require.NoError(t, err)
	assert.NotNil(t, r)

	_, err = accountResolver(env(map[string]string{"ACCOUNT_PAYMENT_URL": "account-payment:8080"}))
	assert.Error(t, err)
}

func TestRun_RefusesToStartWithAnUnusableAccountPaymentURL(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": testDBURL, "ACCOUNT_PAYMENT_URL": "account-payment"}))
	assert.ErrorContains(t, err, "Account Payment URL")
}

// The whole flow of rating an order by hand: the operator names the order and the rates, Rating reads
// the order from Order Management with its own token and rates that, never what the body says.
func TestRun_RatesACompletedOrderFromOrderManagementAndRefusesABodyThatSuppliesIt(t *testing.T) {
	orderID := uuid.NewString()
	customer := "cust-" + uuid.NewString()
	var asked atomic.Int64
	om := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "))
		if r.URL.Path != "/tmf-api/productOrderingManagement/v4/productOrder/"+orderID {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"id":"`+orderID+`","state":"completed","relatedParty":[{"id":"`+customer+`","role":"customer"}],
			"productOrderItem":[{"id":"i-1","offeringId":"o","quantity":2,"itemPrice":[{"priceType":"recurring","unitPrice":10,"currency":"EUR"}]}]}`)
	}))
	defer om.Close()

	dbURL := newDatabase(t, "rating_order_by_hand")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{
			"DB_URL": dbURL, "HTTP_PORT": testProbePort, "ORDER_MANAGEMENT_URL": om.URL,
			"AUTH_TOKEN_URL": strings.TrimRight(testIssuer.URL, "/") + "/token", "ORDER_MANAGEMENT_CLIENT_ID": "rating",
		}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()
	post := func(body string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, base+"/tmf-api/rating/v1/orderRating", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+token("ops-1", "", "order:rate"))
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(raw)
	}

	// A body that names another customer or its own prices never reaches Order Management or the store.
	code, _ := post(`{"orderId":"` + orderID + `","customerId":"victim","items":[{"id":"i-1"}],"taxRates":{"i-1":0.2}}`)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Zero(t, asked.Load())

	code, raw := post(`{"orderId":"` + orderID + `","taxRates":{"i-1":0.2}}`)
	require.Equal(t, http.StatusCreated, code, raw)
	var charges []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &charges))
	require.Len(t, charges, 1)
	assert.Equal(t, 24.0, charges[0]["taxIncludedAmount"].(map[string]any)["value"], "2 x 10.00 + 20%, the stored price")
	_, scope := testIssuer.Calls()
	assert.Equal(t, "order:read:any", scope, "Rating reads the order with its own token and scope")

	code, raw = post(`{"orderId":"` + orderID + `","taxRates":{"i-1":0.2}}`)
	assert.Equal(t, http.StatusConflict, code, raw)
	code, raw = post(`{"orderId":"` + uuid.NewString() + `","taxRates":{"i-1":0.2}}`)
	assert.Equal(t, http.StatusNotFound, code, raw)
}
