package apiauthtest_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
)

func payload(t *testing.T, token string) map[string]any {
	t.Helper()
	parts := strings.Split(token, ".")
	require.Len(t, parts, 3)
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func TestTokenClaims(t *testing.T) {
	iss := apiauthtest.New(t)
	m := payload(t, iss.Token(apiauthtest.Claims{Sub: "u", Scopes: []string{"a", "b"}, Permissions: []string{"c"}, Customer: "c-1"}))
	assert.Equal(t, "u", m["sub"])
	assert.Equal(t, iss.URL, m["iss"])
	assert.Equal(t, []any{apiauthtest.Audience}, m["aud"])
	assert.Equal(t, "a b", m["scope"])
	assert.Equal(t, []any{"c"}, m["permissions"])
	assert.Equal(t, "c-1", m[apiauth.DefaultCustomerClaimKey])

	bare := payload(t, iss.Token(apiauthtest.Claims{}))
	for _, k := range []string{"sub", "scope", "permissions", apiauth.DefaultCustomerClaimKey} {
		assert.NotContains(t, bare, k)
	}
}

func TestEndpoints(t *testing.T) {
	iss := apiauthtest.New(t)
	for _, path := range []string{".well-known/openid-configuration", ".well-known/jwks.json"} {
		resp, err := http.Get(iss.URL + path)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode, path)
	}
	n, _ := iss.Calls()
	assert.Zero(t, n)
	assert.Equal(t, apiauth.Config{IssuerURL: iss.URL, Audience: apiauthtest.Audience}, iss.Config())

	resp, err := http.PostForm(iss.URL+"token", url.Values{"client_id": {"svc"}, "scope": {"x y"}})
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	m := payload(t, out.AccessToken)
	assert.Equal(t, "svc", m["sub"])
	assert.Equal(t, "x y", m["scope"])
	n, scope := iss.Calls()
	assert.Equal(t, 1, n)
	assert.Equal(t, "x y", scope)
}

func TestTokenOverrides(t *testing.T) {
	iss := apiauthtest.New(t)
	m := payload(t, iss.Token(apiauthtest.Claims{Sub: "u", Audience: "other", Issuer: "https://elsewhere/", TTL: -time.Hour, Alg: "none"}))
	assert.Equal(t, []any{"other"}, m["aud"])
	assert.Equal(t, "https://elsewhere/", m["iss"])
	assert.Less(t, m["exp"], m["iat"])
	good, bad := iss.Token(apiauthtest.Claims{Sub: "u"}), iss.Token(apiauthtest.Claims{Sub: "u", BadSignature: true})
	assert.NotEqual(t, good[strings.LastIndex(good, "."):], bad[strings.LastIndex(bad, "."):])
}
