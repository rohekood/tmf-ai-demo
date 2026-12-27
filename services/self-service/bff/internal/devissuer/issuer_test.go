package devissuer

import (
	"bytes"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTest(t *testing.T) *Issuer {
	t.Helper()
	iss, err := New(Config{Issuer: "http://issuer.test:9000/", Audience: "http://localhost/api"})
	if err != nil {
		t.Fatal(err)
	}
	iss.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	return iss
}

func do(t *testing.T, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rr
}

func decodePart(t *testing.T, part string, v any) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

func TestNew_Errors(t *testing.T) {
	old := generateKey
	t.Cleanup(func() { generateKey = old })
	generateKey = func() (*rsa.PrivateKey, error) { return nil, errors.New("no entropy") }
	if _, err := New(Config{Issuer: "http://x/", Audience: "a"}); err == nil {
		t.Error("expected key generation error")
	}
	generateKey = old
	for _, cfg := range []Config{{Audience: "a"}, {Issuer: "http://x/"}} {
		if _, err := New(cfg); err == nil {
			t.Errorf("expected config error for %+v", cfg)
		}
	}
}

func TestHealthAndDiscovery(t *testing.T) {
	h := newTest(t).Handler()
	if rr := do(t, h, http.MethodGet, "/healthz", ""); rr.Code != http.StatusOK {
		t.Errorf("healthz = %d", rr.Code)
	}
	rr := do(t, h, http.MethodGet, "/.well-known/openid-configuration", "")
	var d map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d["issuer"] != "http://issuer.test:9000/" || d["jwks_uri"] != "http://issuer.test:9000/.well-known/jwks.json" {
		t.Errorf("discovery = %v", d)
	}
}

func TestMintedTokenVerifiesAgainstJWKS(t *testing.T) {
	iss := newTest(t)
	h := iss.Handler()

	var jwks struct {
		Keys []map[string]string `json:"keys"`
	}
	if err := json.Unmarshal(do(t, h, http.MethodGet, "/.well-known/jwks.json", "").Body.Bytes(), &jwks); err != nil || len(jwks.Keys) != 1 {
		t.Fatalf("jwks = %v, %v", jwks, err)
	}
	k := jwks.Keys[0]
	nRaw, _ := base64.RawURLEncoding.DecodeString(k["n"])
	eRaw, _ := base64.RawURLEncoding.DecodeString(k["e"])
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nRaw), E: int(new(big.Int).SetBytes(eRaw).Int64())}

	rr := do(t, h, http.MethodPost, "/token", `{"sub":"auth0|alice","email":"a@x.io","roles":["admin"],"scopes":["read:customers","delete:parties"]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("token = %d %s", rr.Code, rr.Body)
	}
	var resp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TokenType != "Bearer" || resp.ExpiresIn != 3600 {
		t.Errorf("resp = %+v", resp)
	}

	parts := strings.Split(resp.AccessToken, ".")
	if len(parts) != 3 {
		t.Fatalf("token parts = %d", len(parts))
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("signature does not verify against the JWKS: %v", err)
	}

	var hdr map[string]string
	decodePart(t, parts[0], &hdr)
	if hdr["alg"] != "RS256" || hdr["kid"] != k["kid"] {
		t.Errorf("header = %v", hdr)
	}
	var claims map[string]any
	decodePart(t, parts[1], &claims)
	if claims["iss"] != "http://issuer.test:9000/" || claims["sub"] != "auth0|alice" ||
		claims["scope"] != "read:customers delete:parties" ||
		claims[DefaultEmailClaimKey] != "a@x.io" ||
		claims["exp"].(float64) != 1_700_003_600 || claims["iat"].(float64) != 1_700_000_000 {
		t.Errorf("claims = %v", claims)
	}
	if roles, _ := claims[DefaultRolesClaimKey].([]any); len(roles) != 1 || roles[0] != "admin" {
		t.Errorf("roles = %v", claims[DefaultRolesClaimKey])
	}
	if aud, _ := claims["aud"].([]any); len(aud) != 1 || aud[0] != "http://localhost/api" {
		t.Errorf("aud = %v", claims["aud"])
	}
}

func TestMint_Options(t *testing.T) {
	iss := newTest(t)
	iss.cfg.RolesClaimKey = "custom/roles"

	tok, ttl, err := iss.Mint(TokenRequest{Sub: "u", Audience: "other", ExpiresIn: 999999999})
	if err != nil {
		t.Fatal(err)
	}
	if ttl != maxTTL {
		t.Errorf("ttl = %v, want clamp to %v", ttl, maxTTL)
	}
	var claims map[string]any
	decodePart(t, strings.Split(tok, ".")[1], &claims)
	if aud, _ := claims["aud"].([]any); aud[0] != "other" {
		t.Errorf("aud = %v", claims["aud"])
	}
	if roles, ok := claims["custom/roles"].([]any); !ok || len(roles) != 0 {
		t.Errorf("empty roles must be an empty array, got %v", claims["custom/roles"])
	}
	if _, ok := claims[DefaultEmailClaimKey]; ok {
		t.Error("email claim must be absent when no email is given")
	}

	if _, ok := claims[DefaultCustomerClaimKey]; ok {
		t.Error("customer claim must be absent when no customer is given")
	}
	custTok, _, err := iss.Mint(TokenRequest{Sub: "u", CustomerID: "cust-1"})
	if err != nil {
		t.Fatal(err)
	}
	var custClaims map[string]any
	decodePart(t, strings.Split(custTok, ".")[1], &custClaims)
	if custClaims[DefaultCustomerClaimKey] != "cust-1" {
		t.Errorf("customer claim = %v", custClaims[DefaultCustomerClaimKey])
	}
	iss.cfg.CustomerClaimKey = "custom/customer"
	custTok, _, _ = iss.Mint(TokenRequest{Sub: "u", CustomerID: "cust-2"})
	decodePart(t, strings.Split(custTok, ".")[1], &custClaims)
	if custClaims["custom/customer"] != "cust-2" {
		t.Errorf("custom customer claim = %v", custClaims)
	}

	_, ttl, _ = iss.Mint(TokenRequest{Sub: "u", ExpiresIn: -60})
	if ttl != -time.Minute {
		t.Errorf("negative expires_in must mint an expired token, ttl = %v", ttl)
	}
}

func TestTokenEndpoint_BadRequests(t *testing.T) {
	h := newTest(t).Handler()
	for name, body := range map[string]string{"not json": "{", "missing sub": `{"roles":["admin"]}`} {
		if rr := do(t, h, http.MethodPost, "/token", body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", name, rr.Code)
		}
	}
	if rr := do(t, h, http.MethodGet, "/token", ""); rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /token = %d, want 405", rr.Code)
	}
}

func TestTokenEndpoint_ClientCredentialsGrant(t *testing.T) {
	iss := newTest(t)
	post := func(form string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rr := httptest.NewRecorder()
		iss.Handler().ServeHTTP(rr, req)
		return rr
	}

	rr := post("grant_type=client_credentials&client_id=self-service-bff&scope=order%3Aread%3Aany+order%3Acancel%3Aany&audience=http%3A%2F%2Fother%2Fapi")
	if rr.Code != http.StatusOK {
		t.Fatalf("grant = %d %s", rr.Code, rr.Body)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Sub   string   `json:"sub"`
		Scope string   `json:"scope"`
		Aud   []string `json:"aud"`
		Roles []string `json:"https://tmf.rohekood.com/roles"`
	}
	decodePart(t, strings.Split(out.AccessToken, ".")[1], &claims)
	if claims.Sub != "self-service-bff" || claims.Scope != "order:read:any order:cancel:any" || len(claims.Aud) != 1 || claims.Aud[0] != "http://other/api" || len(claims.Roles) != 0 {
		t.Errorf("claims = %+v", claims)
	}

	if rr := post("grant_type=client_credentials&client_id=x"); rr.Code != http.StatusOK {
		t.Errorf("no scope or audience = %d, want 200", rr.Code)
	}
	for name, tc := range map[string]struct{ form, want string }{
		"other grant":          {"grant_type=password&client_id=x", "unsupported_grant_type"},
		"no grant":             {"client_id=x", "unsupported_grant_type"},
		"no client":            {"grant_type=client_credentials", ""},
		"malformed form":       {"grant_type=%zz", "invalid_request"},
		"form larger than 64K": {"grant_type=client_credentials&client_id=" + strings.Repeat("a", 1<<17), "invalid_request"},
	} {
		rr := post(tc.form)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", name, rr.Code)
		}
		if tc.want != "" && !strings.Contains(rr.Body.String(), tc.want) {
			t.Errorf("%s body = %s, want %s", name, rr.Body, tc.want)
		}
	}
}

type failSigner struct{ crypto.Signer }

func (failSigner) Sign(io.Reader, []byte, crypto.SignerOpts) ([]byte, error) {
	return nil, errors.New("hsm offline")
}

func TestTokenEndpoint_SignFailure(t *testing.T) {
	iss := newTest(t)
	iss.signer = failSigner{iss.signer}
	if rr := do(t, iss.Handler(), http.MethodPost, "/token", `{"sub":"u"}`); rr.Code != http.StatusInternalServerError {
		t.Errorf("sign failure = %d, want 500", rr.Code)
	}
}

func TestCORS(t *testing.T) {
	iss, err := New(Config{Issuer: "http://x/", Audience: "a", AllowedOrigins: []string{"http://localhost:5173"}})
	if err != nil {
		t.Fatal(err)
	}
	h := iss.Handler()
	req := func(method, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/healthz", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		return rr
	}
	pre := req(http.MethodOptions, "http://localhost:5173")
	if pre.Code != http.StatusNoContent || pre.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" ||
		!strings.Contains(pre.Header().Get("Access-Control-Allow-Headers"), "Content-Type") {
		t.Errorf("preflight = %d %v", pre.Code, pre.Header())
	}
	get := req(http.MethodGet, "http://localhost:5173")
	if get.Code != http.StatusOK || get.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
		t.Errorf("allowed origin = %d %v", get.Code, get.Header())
	}
	for _, origin := range []string{"", "http://evil.example"} {
		if rr := req(http.MethodOptions, origin); rr.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("origin %q must get no CORS header: %v", origin, rr.Header())
		}
	}
}

func TestCORS_VaryOriginOnEveryResponse(t *testing.T) {
	with, err := New(Config{Issuer: "http://x/", Audience: "a", AllowedOrigins: []string{"http://localhost:5173"}})
	if err != nil {
		t.Fatal(err)
	}
	without := newTest(t)
	for _, origin := range []string{"", "http://localhost:5173", "http://evil.example"} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			r := httptest.NewRequest(method, "/healthz", nil)
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
			rr := httptest.NewRecorder()
			with.Handler().ServeHTTP(rr, r)
			if got := rr.Header().Values("Vary"); len(got) != 1 || got[0] != "Origin" {
				t.Errorf("%s origin %q: Vary = %v, want [Origin]", method, origin, got)
			}
		}
	}
	// Mux-generated and handler errors must carry Vary too: cors() wraps the whole mux.
	for _, c := range []struct {
		name, method, path, body string
		status                   int
	}{
		{"404 unknown path", http.MethodGet, "/nope", "", http.StatusNotFound},
		{"405 wrong method", http.MethodDelete, "/token", "", http.StatusMethodNotAllowed},
		{"400 bad token request", http.MethodPost, "/token", "not json", http.StatusBadRequest},
	} {
		for _, origin := range []string{"", "http://localhost:5173", "http://evil.example"} {
			r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			if origin != "" {
				r.Header.Set("Origin", origin)
			}
			rr := httptest.NewRecorder()
			with.Handler().ServeHTTP(rr, r)
			if rr.Code != c.status {
				t.Errorf("%s origin %q: status = %d, want %d", c.name, origin, rr.Code, c.status)
			}
			if got := rr.Header().Values("Vary"); len(got) != 1 || got[0] != "Origin" {
				t.Errorf("%s origin %q: Vary = %v, want [Origin]", c.name, origin, got)
			}
		}
	}
	rr := httptest.NewRecorder()
	without.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if got := rr.Header().Values("Vary"); len(got) != 0 {
		t.Errorf("no allowed origins: Vary = %v, want none", got)
	}
}

func TestTokenEndpoint_SignFailureDoesNotLeakError(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	iss := newTest(t)
	iss.signer = failSigner{iss.signer}
	rr := do(t, iss.Handler(), http.MethodPost, "/token", `{"sub":"u"}`)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "hsm offline") {
		t.Errorf("body leaks the raw error: %s", rr.Body)
	}
	if !strings.Contains(rr.Body.String(), "failed to issue token") {
		t.Errorf("body = %s, want the generic message", rr.Body)
	}
	if !strings.Contains(logs.String(), "hsm offline") {
		t.Errorf("raw error is not logged: %s", logs.String())
	}
}
