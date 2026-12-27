package main

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/adapter/gateway"
)

func gwEnv(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }

func TestNewGateway(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string // error text, empty: accepted
	}{
		"default is the mock outside production":        {nil, ""},
		"named mock":                                    {map[string]string{"GATEWAY_PROVIDER": " Mock "}, ""},
		"staging may run it":                            {map[string]string{"APP_ENV": "staging"}, ""},
		"unknown provider":                              {map[string]string{"GATEWAY_PROVIDER": "acme"}, `GATEWAY_PROVIDER "acme" is unknown`},
		"unknown provider is refused in production too": {map[string]string{"GATEWAY_PROVIDER": "acme", "APP_ENV": "production"}, "is unknown"},
		"production refuses the default":                {map[string]string{"APP_ENV": "production"}, "refused with APP_ENV=production"},
		"production refuses the named mock":             {map[string]string{"APP_ENV": " Production ", "GATEWAY_PROVIDER": "mock"}, "refused with APP_ENV=production"},
		"prod is production too":                        {map[string]string{"APP_ENV": "PROD"}, "refused with APP_ENV=production"},
		"production refuses with the override false":    {map[string]string{"APP_ENV": "production", "GATEWAY_ALLOW_MOCK": "false"}, "refused with APP_ENV=production"},
		"production accepts the explicit override":      {map[string]string{"APP_ENV": "production", "GATEWAY_ALLOW_MOCK": "true"}, ""},
		"production rejects a malformed override":       {map[string]string{"APP_ENV": "production", "GATEWAY_ALLOW_MOCK": "yes please"}, "GATEWAY_ALLOW_MOCK must be true or false"},
		"the override means nothing outside production": {map[string]string{"GATEWAY_ALLOW_MOCK": "garbage"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			g, err := newGateway(gwEnv(tc.env))
			if tc.want == "" {
				require.NoError(t, err)
				assert.IsType(t, &gateway.Mock{}, g)
				return
			}
			require.Error(t, err)
			assert.Nil(t, g)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestNewGatewayWarnsWhenTheMockRunsInProduction(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	_, err := newGateway(gwEnv(map[string]string{"APP_ENV": "production", "GATEWAY_ALLOW_MOCK": "true"}))
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "running the mock payment gateway in production")

	buf.Reset()
	_, err = newGateway(gwEnv(nil))
	require.NoError(t, err)
	assert.Empty(t, buf.String())
}

// run refuses a bad gateway choice at once, before it opens the database or the broker.
func TestRun_RefusesTheMockGatewayInProduction(t *testing.T) {
	err := run(context.Background(), gwEnv(map[string]string{"APP_ENV": "production", "DB_URL": "postgres://unreachable.invalid/x"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refused with APP_ENV=production")

	err = run(context.Background(), gwEnv(map[string]string{"GATEWAY_PROVIDER": "acme", "DB_URL": "postgres://unreachable.invalid/x"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is unknown")
}
