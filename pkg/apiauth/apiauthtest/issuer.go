// Package apiauthtest is test support for services that authenticate with pkg/apiauth: an in-process
// OIDC issuer (discovery, JWKS and a client-credentials token endpoint) that mints RS256 tokens with
// any subject, scopes and customer. It is for tests only and must never be imported by production
// code (pkg/rabbitmq/import_guard_test.go fails the build of any non-test file that does).
package apiauthtest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/apiauth"
)

// Audience is the audience of the tokens Issuer mints unless a Claims says otherwise.
const Audience = "http://localhost/api"

// Claims describes a token to mint. Sub is required.
type Claims struct {
	Sub    string
	Scopes []string
	// Permissions are put in the "permissions" array instead of the "scope" string (Auth0 RBAC).
	Permissions []string
	Customer    string
	Audience    string        // default Audience
	Issuer      string        // default the issuer's own URL
	TTL         time.Duration // default 1h; negative mints an expired token
	Alg         string        // default RS256; anything else only changes the header
	// BadSignature corrupts the signature.
	BadSignature bool
}

// Issuer is a running test issuer.
type Issuer struct {
	// URL is the issuer: the "iss" value, with its trailing slash.
	URL    string
	key    *rsa.PrivateKey
	mu     sync.Mutex
	tokens int
	scope  string
	scopes []string
}

// New starts an issuer that is stopped when the test ends.
func New(t testing.TB) *Issuer {
	t.Helper()
	i, stop := Start()
	t.Cleanup(stop)
	return i
}

// Start starts an issuer for a TestMain, which has no testing.TB; call stop when the tests are done.
func Start() (i *Issuer, stop func()) {
	// Neither key generation nor signing can fail with crypto/rand and a 2048-bit key.
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	i = &Issuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"issuer": i.URL, "jwks_uri": i.URL + ".well-known/jwks.json"})
	})
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "test",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		scope := r.PostForm.Get("scope")
		i.mu.Lock()
		i.tokens++
		i.scope = scope
		i.scopes = append(i.scopes, scope)
		i.mu.Unlock()
		writeJSON(w, map[string]any{
			"access_token": i.Token(Claims{Sub: r.PostForm.Get("client_id"), Scopes: strings.Fields(scope)}),
			"token_type":   "Bearer", "expires_in": 3600,
		})
	})
	server := httptest.NewServer(mux)
	i.URL = server.URL + "/"
	return i, server.Close
}

// Calls returns how many times the token endpoint was called and the scope the last call asked for.
func (i *Issuer) Calls() (int, string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.tokens, i.scope
}

// Scopes returns the scope of every token request, in order, so a test can assert that none asked
// for more (or other) than it should, not only the last one.
func (i *Issuer) Scopes() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.scopes...)
}

// Config is the apiauth.Config a service under test uses to trust the issuer.
func (i *Issuer) Config() apiauth.Config {
	return apiauth.Config{IssuerURL: i.URL, Audience: Audience}
}

// Token mints a token for c.
func (i *Issuer) Token(c Claims) string {
	if c.Audience == "" {
		c.Audience = Audience
	}
	if c.Issuer == "" {
		c.Issuer = i.URL
	}
	if c.TTL == 0 {
		c.TTL = time.Hour
	}
	if c.Alg == "" {
		c.Alg = "RS256"
	}
	now := time.Now()
	body := map[string]any{
		"iss": c.Issuer, "sub": c.Sub, "aud": []string{c.Audience},
		"iat": now.Unix(), "exp": now.Add(c.TTL).Unix(),
	}
	if c.Sub == "" {
		delete(body, "sub")
	}
	if len(c.Scopes) > 0 {
		body["scope"] = strings.Join(c.Scopes, " ")
	}
	if len(c.Permissions) > 0 {
		body["permissions"] = c.Permissions
	}
	if c.Customer != "" {
		body[apiauth.DefaultCustomerClaimKey] = c.Customer
	}
	header, _ := json.Marshal(map[string]string{"alg": c.Alg, "typ": "JWT", "kid": "test"})
	payload, _ := json.Marshal(body)
	signingInput := b64(header) + "." + b64(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, digest[:])
	if c.BadSignature {
		sig[0] ^= 0xff
	}
	return signingInput + "." + b64(sig)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Tamper returns token with its signature altered, so it can never verify. It changes the first
// character of the signature, whose six bits are all significant. Never cut or overwrite the tail
// of a token instead: the last character of a base64url signature carries unused bits that the
// decoder ignores, so replacing the last two characters leaves the token valid in 1 of 256 runs.
func Tamper(token string) string {
	dot := strings.LastIndexByte(token, '.')
	if dot < 0 || dot == len(token)-1 {
		return token + "x"
	}
	first := byte('A')
	if token[dot+1] == first {
		first = 'B'
	}
	return token[:dot+1] + string(first) + token[dot+2:]
}
