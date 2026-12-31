package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
	prabbit "tmf/pkg/rabbitmq"
)

func TestUsageAuth(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	a, err := usageAuth(env(nil))
	require.NoError(t, err)
	assert.Nil(t, a, "no issuer configured: the endpoint is a 503, and the interface is really nil")

	for name, m := range map[string]map[string]string{
		"issuer only":   {"AUTH_ISSUER_URL": "https://issuer.example/"},
		"audience only": {"AUTH_AUDIENCE": "api"},
	} {
		_, err := usageAuth(env(m))
		assert.Error(t, err, name+": half a configuration is a startup error, never an open endpoint")
	}

	a, err = usageAuth(env(map[string]string{"AUTH_ISSUER_URL": "https://issuer.example/", "AUTH_AUDIENCE": "api"}))
	require.NoError(t, err)
	assert.NotNil(t, a)
}

func TestRun_RejectsAHalfConfiguredIssuerBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "AUTH_AUDIENCE":
			return "api"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTH_ISSUER_URL")
}

func postJSON(t *testing.T, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestRun_WithoutAnIssuerTheUsagePriceEndpointIs503(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			if k == "HTTP_PORT" {
				return testProbePort
			}
			return testEnv(k)
		})
	}()
	port := probePort()
	waitProbe(t, port, "/healthz", http.StatusOK)

	status, body := postJSON(t, "http://127.0.0.1:"+port+"/tmf-api/pricing/v1/usagePrice", "", `{}`)

	assert.Equal(t, http.StatusServiceUnavailable, status, body)
	cancel()
	require.NoError(t, <-done)
}

// TestRun_PricesUsageEndToEnd drives the real wiring: the usage price replica is fed by a catalog
// event, the tier by a customer event, and Rating's call (a bearer token of the scope usage:price)
// is answered on the probe port with the net and tax of the whole quantity; a token without the
// scope, and a usage type without a price, are refused.
func TestRun_PricesUsageEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "pricing_usage")
	issuer := apiauthtest.New(t)
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "HTTP_PORT":
			return testProbePort
		case "AUTH_ISSUER_URL":
			return issuer.URL
		case "AUTH_AUDIENCE":
			return apiauthtest.Audience
		case "PRICING_VAT_RATE":
			return "0.25"
		case "PRICING_TAX_RATES":
			return "reduced=0.10"
		}
		return testEnv(k)
	}
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	for _, ex := range []string{"catalog_events", "tmf.events"} {
		require.NoError(t, pub.DeclareTopicExchange(ex, true, false, false, false))
	}
	offeringID, customerID := uuid.NewString(), uuid.NewString()
	require.Eventually(t, func() bool {
		bg := context.Background()
		_ = pub.Publish(bg, "catalog_events", "evt.catalog.offering.created", map[string]any{"productOffering": map[string]any{
			"id": offeringID, "productOfferingPrice": []map[string]any{
				{"priceType": "recurring", "price": map[string]any{"unit": "EUR", "value": 10}},
				{"priceType": "usage", "unitOfMeasure": "data-mb", "price": map[string]any{"unit": "EUR", "value": 0.0005},
					"tax": []map[string]any{{"taxCategory": "reduced"}}}}}})
		_ = pub.Publish(bg, "tmf.events", "evt.customer.updated", map[string]any{
			"id": customerID, "characteristics": []map[string]any{{"name": "tier", "value": "VIP"}}})
		var usage, tiers int64
		return db.Raw("SELECT count(*) FROM usage_prices WHERE offering_id = ?", offeringID).Scan(&usage).Error == nil && usage == 1 &&
			db.Raw("SELECT count(*) FROM customer_tiers WHERE id = ?", customerID).Scan(&tiers).Error == nil && tiers == 1
	}, 30*time.Second, 500*time.Millisecond, "the replicas were not fed")

	url := "http://127.0.0.1:" + port + "/tmf-api/pricing/v1/usagePrice"
	ask := func(usageType string) string {
		return `{"customerId":"` + customerID + `","offeringId":"` + offeringID + `","usageType":"` + usageType + `","quantity":1500,"usageDate":"2026-12-30T11:00:00Z"}`
	}
	token := issuer.Token(apiauthtest.Claims{Sub: "rating-client", Scopes: []string{"usage:price"}})

	status, body := postJSON(t, url, token, ask("data-mb"))
	require.Equal(t, http.StatusOK, status, body)
	// 0.0005 x 1500 = 0.75, less the 20% VIP discount = 0.60; reduced VAT 10% = 0.06.
	var answer struct {
		Currency  string      `json:"currency"`
		NetAmount json.Number `json:"netAmount"`
		TaxAmount json.Number `json:"taxAmount"`
		TaxRate   json.Number `json:"taxRate"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &answer))
	assert.Equal(t, "EUR", answer.Currency)
	assert.Equal(t, "0.60", answer.NetAmount.String())
	assert.Equal(t, "0.06", answer.TaxAmount.String())
	assert.Equal(t, "0.1", answer.TaxRate.String())

	status, _ = postJSON(t, url, token, ask("roaming"))
	assert.Equal(t, http.StatusNotFound, status)
	status, _ = postJSON(t, url, issuer.Token(apiauthtest.Claims{Sub: "x", Scopes: []string{"usage:write"}}), ask("data-mb"))
	assert.Equal(t, http.StatusForbidden, status)
	status, _ = postJSON(t, url, "", ask("data-mb"))
	assert.Equal(t, http.StatusUnauthorized, status)
}
