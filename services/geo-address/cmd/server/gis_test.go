package main

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func env(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }

func TestCheckGISProvider(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string // error text, empty: accepted
	}{
		"default is the stand-in outside production": {nil, ""},
		"named stand-in":     {map[string]string{"GEO_GIS_PROVIDER": " StandIn "}, ""},
		"staging may run it": {map[string]string{"APP_ENV": "staging"}, ""},
		"unknown provider":   {map[string]string{"GEO_GIS_PROVIDER": "acme"}, `GEO_GIS_PROVIDER "acme" is unknown`},
		"unknown provider is refused in production too": {map[string]string{"GEO_GIS_PROVIDER": "acme", "APP_ENV": "production"}, "is unknown"},
		"production refuses the default":                {map[string]string{"APP_ENV": "production"}, "refused with APP_ENV=production"},
		"production refuses the named stand-in":         {map[string]string{"APP_ENV": " Production ", "GEO_GIS_PROVIDER": "standin"}, "refused with APP_ENV=production"},
		"prod is production too":                        {map[string]string{"APP_ENV": "PROD"}, "refused with APP_ENV=production"},
		"production refuses with the override false":    {map[string]string{"APP_ENV": "production", "GEO_GIS_ALLOW_STANDIN": "false"}, "refused with APP_ENV=production"},
		"production accepts the explicit override":      {map[string]string{"APP_ENV": "production", "GEO_GIS_ALLOW_STANDIN": "true"}, ""},
		"production rejects a malformed override":       {map[string]string{"APP_ENV": "production", "GEO_GIS_ALLOW_STANDIN": "yes please"}, "GEO_GIS_ALLOW_STANDIN must be true or false"},
		"the override means nothing outside production": {map[string]string{"GEO_GIS_ALLOW_STANDIN": "garbage"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkGISProvider(env(tc.env))
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestCheckGISProviderWarnsWhenTheStandInRunsInProduction(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	require.NoError(t, checkGISProvider(env(map[string]string{"APP_ENV": "production", "GEO_GIS_ALLOW_STANDIN": "true"})))
	assert.Contains(t, buf.String(), "running the stand-in GIS in production")

	buf.Reset()
	require.NoError(t, checkGISProvider(env(nil)))
	assert.Empty(t, buf.String())
}

// run refuses a bad GIS choice at once, before it opens the database or the broker.
func TestRun_RefusesTheStandInGISInProduction(t *testing.T) {
	err := run(context.Background(), env(map[string]string{"APP_ENV": "production", "DB_URL": "postgres://unreachable.invalid/x"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refused with APP_ENV=production")

	err = run(context.Background(), env(map[string]string{"GEO_GIS_PROVIDER": "acme", "DB_URL": "postgres://unreachable.invalid/x"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is unknown")
}
