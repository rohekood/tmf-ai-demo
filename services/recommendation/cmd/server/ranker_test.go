package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/adapter/ranker"
)

func TestRankerFromEnv(t *testing.T) {
	cfg, err := rankerFromEnv(env(nil))
	require.NoError(t, err)
	assert.Nil(t, cfg.ranker, "the rule order is the default")
	assert.Nil(t, rankerOptions(cfg))

	cfg, err = rankerFromEnv(env(map[string]string{"RECOMMENDATION_RANKER": " Mock "}))
	require.NoError(t, err)
	assert.Equal(t, ranker.Mock{}, cfg.ranker)
	assert.Len(t, rankerOptions(cfg), 1)

	cfg, err = rankerFromEnv(env(map[string]string{"RECOMMENDATION_RANKER": "rule"}))
	require.NoError(t, err)
	assert.Nil(t, cfg.ranker)

	cfg, err = rankerFromEnv(env(map[string]string{
		"RECOMMENDATION_RANKER": "http", "RECOMMENDATION_RANKER_URL": "https://rank.example/v1", "RECOMMENDATION_RANKER_API_KEY": "k",
		"RECOMMENDATION_RANKER_TIMEOUT": "500ms", "APP_ENV": "production",
	}))
	require.NoError(t, err)
	assert.IsType(t, &ranker.HTTP{}, cfg.ranker)
	assert.Equal(t, "500ms", cfg.timeout.String())
}

func TestRankerFromEnvRefusals(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		want string
	}{
		"unknown provider":   {map[string]string{"RECOMMENDATION_RANKER": "gpt"}, "invalid RECOMMENDATION_RANKER"},
		"bad timeout":        {map[string]string{"RECOMMENDATION_RANKER_TIMEOUT": "soon"}, "RECOMMENDATION_RANKER_TIMEOUT"},
		"zero timeout":       {map[string]string{"RECOMMENDATION_RANKER_TIMEOUT": "0s"}, "RECOMMENDATION_RANKER_TIMEOUT"},
		"mock in prod":       {map[string]string{"RECOMMENDATION_RANKER": "mock", "APP_ENV": "prod"}, "refused with APP_ENV=production"},
		"http without url":   {map[string]string{"RECOMMENDATION_RANKER": "http"}, "RECOMMENDATION_RANKER_URL"},
		"http bad scheme":    {map[string]string{"RECOMMENDATION_RANKER": "http", "RECOMMENDATION_RANKER_URL": "ftp://x"}, "RECOMMENDATION_RANKER_URL"},
		"http unparsable":    {map[string]string{"RECOMMENDATION_RANKER": "http", "RECOMMENDATION_RANKER_URL": "://x"}, "RECOMMENDATION_RANKER_URL"},
		"plain http in prod": {map[string]string{"RECOMMENDATION_RANKER": "http", "RECOMMENDATION_RANKER_URL": "http://x", "APP_ENV": "Production"}, "must be https"},
	}
	for name, c := range cases {
		_, err := rankerFromEnv(env(c.env))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), c.want, name)
	}

	_, err := rankerFromEnv(env(map[string]string{"RECOMMENDATION_RANKER": "mock", "APP_ENV": "production", "RECOMMENDATION_RANKER_ALLOW_MOCK": "true"}))
	assert.NoError(t, err, "an explicit opt-in allows the mock")
	assert.False(t, isProduction("staging"))
}

func TestRun_RefusesAnInvalidRankerBeforeConnecting(t *testing.T) {
	err := run(context.Background(), env(map[string]string{"RECOMMENDATION_RANKER": "nope"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RECOMMENDATION_RANKER")
}

func TestRun_ReRanksWithTheConfiguredProvider(t *testing.T) {
	var form url.Values
	tokenURL := issuer(t, &form)
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"status":"created","productOffering":{"id":"fiber-500"}}]`))
	}))
	defer inv.Close()
	var sent atomic.Value
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent.Store(string(b))
		_, _ = w.Write([]byte(`{"ranking":["router","fiber-1000"]}`))
	}))
	defer provider.Close()
	useClient(t, &fakeClient{replies: map[string]string{
		"query.customer.get":          `{"id":"c-1","name":"Ada Lovelace","email":"ada@example.com","tier":"Standard","status":"Active"}`,
		"query.catalog.category.list": `[{"id":"k1","name":"Fiber"},{"id":"k2","name":"Devices"}]`,
		"query.catalog.offering.list": `[
		  {"id":"fiber-500","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k1"],"productOfferingPrice":[{"priceType":"recurring","price":{"value":29.9,"unit":"EUR"}}]},
		  {"id":"fiber-1000","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k1"],"productOfferingPrice":[{"priceType":"recurring","price":{"value":49.9,"unit":"EUR"}}]},
		  {"id":"router","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k2"],"productOfferingPrice":[{"priceType":"recurring","price":{"value":4.9,"unit":"EUR"}}]}]`,
	}}, nil)
	port := boundPort(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{
			"PRODUCT_INVENTORY_URL": inv.URL, "AUTH_TOKEN_URL": tokenURL,
			"RECOMMENDATION_RANKER": "http", "RECOMMENDATION_RANKER_URL": provider.URL,
		}))
	}()
	resp, err := http.Post("http://127.0.0.1:"+port()+"/tmf-api/recommendationManagement/v4/queryProductRecommendation", "application/json",
		strings.NewReader(`{"relatedParty":[{"id":"c-1","role":"customer"}]}`))
	require.NoError(t, err)
	var out struct {
		Items []struct {
			Offering struct{ ID string } `json:"productOffering"`
		} `json:"recommendationItem"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	_ = resp.Body.Close()
	require.Len(t, out.Items, 2)
	assert.Equal(t, "router", out.Items[0].Offering.ID, "the provider's order is used")
	assert.Equal(t, "fiber-1000", out.Items[1].Offering.ID)
	body, _ := sent.Load().(string)
	for _, secret := range []string{"c-1", "Ada", "ada@example.com"} {
		assert.NotContains(t, body, secret, "no customer data reaches the provider")
	}
	cancel()
	require.NoError(t, <-done)
}
