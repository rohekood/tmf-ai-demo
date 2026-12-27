package apiauth_test

import (
	"context"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfigFromEnv(t *testing.T) {
	ok := map[string]string{"AUTH_ISSUER_URL": "https://tenant.example/", "AUTH_AUDIENCE": "api"}
	cfg, err := apiauth.ConfigFromEnv(env(ok))
	require.NoError(t, err)
	assert.Equal(t, apiauth.Config{IssuerURL: "https://tenant.example/", Audience: "api", CustomerClaimKey: apiauth.DefaultCustomerClaimKey}, cfg)

	custom, err := apiauth.ConfigFromEnv(env(map[string]string{"AUTH_ISSUER_URL": "https://t/", "AUTH_AUDIENCE": "a", "CUSTOMER_ID_CLAIM_KEY": "urn:cust"}))
	require.NoError(t, err)
	assert.Equal(t, "urn:cust", custom.CustomerClaimKey)

	local, err := apiauth.ConfigFromEnv(env(map[string]string{"AUTH_ISSUER_URL": "http://token-issuer:9000/", "AUTH_AUDIENCE": "a", "APP_ENV": "staging"}))
	require.NoError(t, err)
	assert.Equal(t, "http://token-issuer:9000/", local.IssuerURL)

	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no issuer":      {map[string]string{"AUTH_AUDIENCE": "a"}, "AUTH_ISSUER_URL environment variable is required"},
		"no audience":    {map[string]string{"AUTH_ISSUER_URL": "https://t/"}, "AUTH_AUDIENCE environment variable is required"},
		"relative":       {map[string]string{"AUTH_ISSUER_URL": "tenant", "AUTH_AUDIENCE": "a"}, "must be an absolute http(s) URL"},
		"bad scheme":     {map[string]string{"AUTH_ISSUER_URL": "ftp://t/", "AUTH_AUDIENCE": "a"}, "must be an absolute http(s) URL"},
		"unparsable":     {map[string]string{"AUTH_ISSUER_URL": "http://[::1", "AUTH_AUDIENCE": "a"}, "must be an absolute http(s) URL"},
		"http in k8s":    {map[string]string{"AUTH_ISSUER_URL": "http://t/", "AUTH_AUDIENCE": "a", "KUBERNETES_SERVICE_HOST": "10.0.0.1"}, "must not run in Kubernetes"},
		"http in prod":   {map[string]string{"AUTH_ISSUER_URL": "http://t/", "AUTH_AUDIENCE": "a", "APP_ENV": "Production"}, "APP_ENV=production"},
		"http in prod 2": {map[string]string{"AUTH_ISSUER_URL": "http://t/", "AUTH_AUDIENCE": "a", "APP_ENV": "prod"}, "APP_ENV=prod"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := apiauth.ConfigFromEnv(env(tc.env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	// https is fine in production and in Kubernetes.
	_, err = apiauth.ConfigFromEnv(env(map[string]string{"AUTH_ISSUER_URL": "https://t/", "AUTH_AUDIENCE": "a", "APP_ENV": "production", "KUBERNETES_SERVICE_HOST": "x"}))
	assert.NoError(t, err)
}

func TestFromEnv(t *testing.T) {
	a, err := apiauth.FromEnv(env(map[string]string{"AUTH_ISSUER_URL": "https://t/", "AUTH_AUDIENCE": "a"}))
	require.NoError(t, err)
	assert.NotNil(t, a)
	_, err = apiauth.FromEnv(env(nil))
	assert.ErrorContains(t, err, "AUTH_ISSUER_URL")
}

func TestPrincipalHasScope(t *testing.T) {
	p := apiauth.Principal{Scopes: []string{"a", "b"}}
	assert.True(t, p.HasScope("a"))
	assert.True(t, p.HasScope("b"))
	assert.False(t, p.HasScope("c"))
	assert.False(t, p.HasScope(""))
	assert.False(t, apiauth.Principal{}.HasScope("a"))
}

func TestPrincipalContext(t *testing.T) {
	_, ok := apiauth.PrincipalFrom(context.Background())
	assert.False(t, ok)
	ctx := apiauth.WithPrincipal(context.Background(), apiauth.Principal{Subject: "u"})
	p, ok := apiauth.PrincipalFrom(ctx)
	assert.True(t, ok)
	assert.Equal(t, "u", p.Subject)
}

func TestNewRequiresIssuerAndAudience(t *testing.T) {
	for _, cfg := range []apiauth.Config{{}, {IssuerURL: "https://t/"}, {Audience: "a"}} {
		_, err := apiauth.New(cfg)
		assert.Error(t, err)
	}
	_, err := apiauth.New(apiauth.Config{IssuerURL: "http://[::1", Audience: "a"})
	assert.ErrorContains(t, err, "invalid issuer URL")
}

func TestAuthenticate(t *testing.T) {
	iss := apiauthtest.New(t)
	a, err := apiauth.New(iss.Config())
	require.NoError(t, err)
	ctx := context.Background()

	t.Run("scope string and customer claim", func(t *testing.T) {
		p, err := a.Authenticate(ctx, iss.Token(apiauthtest.Claims{Sub: "u1", Scopes: []string{"order:read", "order:cancel"}, Customer: "c-1"}))
		require.NoError(t, err)
		assert.Equal(t, apiauth.Principal{Subject: "u1", Scopes: []string{"order:read", "order:cancel"}, CustomerID: "c-1"}, p)
	})
	t.Run("permissions array", func(t *testing.T) {
		p, err := a.Authenticate(ctx, iss.Token(apiauthtest.Claims{Sub: "u1", Permissions: []string{"order:read"}}))
		require.NoError(t, err)
		assert.Equal(t, []string{"order:read"}, p.Scopes)
		assert.Empty(t, p.CustomerID)
	})
	t.Run("no scopes", func(t *testing.T) {
		p, err := a.Authenticate(ctx, iss.Token(apiauthtest.Claims{Sub: "u1"}))
		require.NoError(t, err)
		assert.Empty(t, p.Scopes)
	})
	t.Run("scope and permissions are merged without duplicates", func(t *testing.T) {
		tok := iss.Token(apiauthtest.Claims{Sub: "u1", Scopes: []string{"a", "b"}, Permissions: []string{"b", "c"}})
		p, err := a.Authenticate(ctx, tok)
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b", "c"}, p.Scopes)
	})
	for name, c := range map[string]apiauthtest.Claims{
		"expired":         {Sub: "u1", TTL: -time.Hour},
		"wrong audience":  {Sub: "u1", Audience: "other"},
		"wrong issuer":    {Sub: "u1", Issuer: "https://evil.example/"},
		"bad signature":   {Sub: "u1", BadSignature: true},
		"no subject":      {},
		"unsigned header": {Sub: "u1", Alg: "none"},
		"RS384 header":    {Sub: "u1", Alg: "RS384"},
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			_, err := a.Authenticate(ctx, iss.Token(c))
			assert.Error(t, err)
		})
	}
	t.Run("rejects HS256 signed with the public key", func(t *testing.T) {
		// Algorithm confusion: the attacker treats the published RSA key as an HMAC secret.
		resp, err := http.Get(iss.URL + ".well-known/jwks.json")
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var jwks struct {
			Keys []struct{ N, E string } `json:"keys"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&jwks))
		require.Len(t, jwks.Keys, 1)
		n, err := base64.RawURLEncoding.DecodeString(jwks.Keys[0].N)
		require.NoError(t, err)
		e, err := base64.RawURLEncoding.DecodeString(jwks.Keys[0].E)
		require.NoError(t, err)
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		der, err := x509.MarshalPKIXPublicKey(pub)
		require.NoError(t, err)
		pemKey := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
		enc := base64.RawURLEncoding.EncodeToString
		header := enc([]byte(`{"alg":"HS256","typ":"JWT","kid":"test"}`))
		payload := enc([]byte(fmt.Sprintf(`{"iss":%q,"sub":"u1","aud":[%q],"exp":%d}`, iss.URL, apiauthtest.Audience, time.Now().Add(time.Hour).Unix())))
		for name, secret := range map[string][]byte{"PEM key": pemKey, "DER key": der, "modulus": n} {
			mac := hmac.New(sha256.New, secret)
			mac.Write([]byte(header + "." + payload))
			_, err := a.Authenticate(ctx, header+"."+payload+"."+enc(mac.Sum(nil)))
			assert.Error(t, err, name)
		}
	})
	t.Run("rejects garbage", func(t *testing.T) {
		_, err := a.Authenticate(ctx, "not-a-jwt")
		assert.Error(t, err)
	})
}

func TestAuthenticateCustomClaimKeyAndOtherKey(t *testing.T) {
	iss := apiauthtest.New(t)
	cfg := iss.Config()
	cfg.CustomerClaimKey = "urn:elsewhere"
	a, err := apiauth.New(cfg)
	require.NoError(t, err)
	// The token carries the default key only: a service configured for another key sees no customer.
	p, err := a.Authenticate(context.Background(), iss.Token(apiauthtest.Claims{Sub: "u", Customer: "c-1"}))
	require.NoError(t, err)
	assert.Empty(t, p.CustomerID)
}

type stubAuth struct {
	p   apiauth.Principal
	err error
	got string
}

func (s *stubAuth) Authenticate(_ context.Context, token string) (apiauth.Principal, error) {
	s.got = token
	return s.p, s.err
}

func TestMiddleware(t *testing.T) {
	var seen apiauth.Principal
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = apiauth.PrincipalFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	call := func(a apiauth.Authenticator, header string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		apiauth.Middleware(a)(next).ServeHTTP(rec, req)
		return rec
	}

	good := &stubAuth{p: apiauth.Principal{Subject: "u", Scopes: []string{"s"}}}
	for _, h := range []string{"Bearer tok", "bearer tok", "BEARER   tok "} {
		seen = apiauth.Principal{}
		rec := call(good, h)
		assert.Equal(t, http.StatusNoContent, rec.Code, h)
		assert.Equal(t, "tok", good.got)
		assert.Equal(t, good.p, seen)
	}

	denied := &stubAuth{err: errors.New("expired")}
	for name, h := range map[string]string{"none": "", "basic": "Basic dXNlcjpwdw==", "empty bearer": "Bearer ", "bearer only": "Bearer", "rejected": "Bearer tok"} {
		seen = apiauth.Principal{}
		rec := call(denied, h)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, name)
		assert.Equal(t, `Bearer realm="tmf-api", error="invalid_token"`, rec.Header().Get("WWW-Authenticate"), name)
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), name)
		assert.JSONEq(t, `{"code":"unauthorized","reason":"a valid bearer token is required"}`, rec.Body.String(), name)
		assert.Empty(t, seen, name)
	}
	// A header that is missing or of another scheme never reaches the authenticator.
	untouched := &stubAuth{}
	call(untouched, "")
	call(untouched, "Basic x")
	assert.Empty(t, untouched.got)
}

func TestMiddlewareWithRealTokens(t *testing.T) {
	iss := apiauthtest.New(t)
	a, err := apiauth.New(iss.Config())
	require.NoError(t, err)
	h := apiauth.Middleware(a)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := apiauth.PrincipalFrom(r.Context())
		_, _ = w.Write([]byte(p.Subject))
	}))
	do := func(tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	assert.Equal(t, "alice", do(iss.Token(apiauthtest.Claims{Sub: "alice"})).Body.String())
	assert.Equal(t, http.StatusUnauthorized, do(iss.Token(apiauthtest.Claims{Sub: "alice", TTL: -time.Hour})).Code)
}
