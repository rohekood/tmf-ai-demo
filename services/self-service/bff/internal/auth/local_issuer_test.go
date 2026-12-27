package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/auth0/go-jwt-middleware/v2/validator"

	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/devissuer"
)

const testAudience = "http://localhost/api"

// startIssuer runs the dev-only local issuer on a test server and returns its
// base URL (with trailing slash, the exact "iss" value) and a mint helper.
func startIssuer(t *testing.T) (string, func(devissuer.TokenRequest) string) {
	t.Helper()
	var handler http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(ts.Close)
	iss, err := devissuer.New(devissuer.Config{Issuer: ts.URL + "/", Audience: testAudience})
	if err != nil {
		t.Fatal(err)
	}
	handler = iss.Handler()
	return ts.URL + "/", func(req devissuer.TokenRequest) string {
		tok, _, err := iss.Mint(req)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
}

func protectedHandler(t *testing.T, v TokenValidator) http.Handler {
	t.Helper()
	return EnsureValidToken(v, "local", testAudience)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		email, _ := EmailFromContext(r.Context())
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": r.Context().Value(rabbitmq.ContextKeyUser), "email": email})
	}))
}

func call(h http.Handler, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/customers", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestLocalValidator_AcceptsLocalIssuerTokens(t *testing.T) {
	issuerURL, mint := startIssuer(t)
	v, err := NewLocalValidator(issuerURL, testAudience)
	if err != nil {
		t.Fatal(err)
	}
	h := protectedHandler(t, v)

	rr := call(h, mint(devissuer.TokenRequest{Sub: "auth0|alice", Email: "alice@example.com", Roles: []string{"admin"}, Scopes: []string{"read:customers"}}))
	if rr.Code != http.StatusOK {
		t.Fatalf("valid local token = %d %s", rr.Code, rr.Body)
	}
	var got map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["sub"] != "auth0|alice" || got["email"] != "alice@example.com" {
		t.Errorf("identity = %v", got)
	}

	// Same token shape is also accepted by the optional (public-route) path.
	req := httptest.NewRequest(http.MethodGet, "/api/qualification/check", nil)
	req.Header.Set("Authorization", "Bearer "+mint(devissuer.TokenRequest{Sub: "u2"}))
	var sawSub any
	OptionalToken(v)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		sawSub = r.Context().Value(rabbitmq.ContextKeyUser)
	})).ServeHTTP(httptest.NewRecorder(), req)
	if sawSub != "u2" {
		t.Errorf("optional auth sub = %v", sawSub)
	}
}

func TestLocalValidator_RejectsBadTokens(t *testing.T) {
	issuerURL, mint := startIssuer(t)
	_, otherMint := startIssuer(t) // a different issuer with its own key: bad signature
	v, err := NewLocalValidator(issuerURL, testAudience)
	if err != nil {
		t.Fatal(err)
	}
	h := protectedHandler(t, v)

	good := mint(devissuer.TokenRequest{Sub: "u"})
	parts := strings.Split(good, ".")
	cases := map[string]string{
		"no token":          "",
		"garbage":           "not-a-jwt",
		"foreign key":       otherMint(devissuer.TokenRequest{Sub: "u"}),
		"tampered payload":  parts[0] + "." + parts[1] + "x." + parts[2],
		"wrong audience":    mint(devissuer.TokenRequest{Sub: "u", Audience: "http://evil/api"}),
		"expired":           mint(devissuer.TokenRequest{Sub: "u", ExpiresIn: -3600}),
		"empty signature":   parts[0] + "." + parts[1] + ".",
		"alg none stripped": parts[0] + "." + parts[1],
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			if rr := call(h, tok); rr.Code != http.StatusUnauthorized {
				t.Errorf("%s = %d, want 401", name, rr.Code)
			}
		})
	}
}

// A BFF configured for Auth0 (the default) must not accept a local issuer token.
func TestAuth0Validator_RejectsLocalIssuerTokens(t *testing.T) {
	_, mint := startIssuer(t)
	v, err := NewAuth0Validator("test.invalid", testAudience)
	if err != nil {
		t.Fatal(err)
	}
	if rr := call(protectedHandler(t, v), mint(devissuer.TokenRequest{Sub: "u"})); rr.Code != http.StatusUnauthorized {
		t.Errorf("local token against the Auth0 validator = %d, want 401", rr.Code)
	}
}

func TestNewLocalValidator_InvalidURL(t *testing.T) {
	if _, err := NewLocalValidator("http://"+string([]byte{0x7f}), testAudience); err == nil {
		t.Error("expected an error for an unparsable issuer URL")
	}
	if _, err := NewLocalValidator("", testAudience); err == nil {
		t.Error("expected the validator to refuse an empty issuer")
	}
}

func TestCustomClaimsAndIdentityHelpers(t *testing.T) {
	old := EmailClaimKey
	t.Cleanup(func() { EmailClaimKey = old })
	EmailClaimKey = "k"

	if err := (CustomClaims{}).Validate(context.Background()); err != nil {
		t.Errorf("Validate = %v", err)
	}
	if got := (CustomClaims{"k": "a@b.c"}).email(); got != "a@b.c" {
		t.Errorf("email = %q", got)
	}
	if got := (CustomClaims{"k": 3}).email(); got != "" {
		t.Errorf("non-string email = %q", got)
	}

	ctx := ContextWithEmail(context.Background(), "x@y.z")
	if e, ok := EmailFromContext(ctx); !ok || e != "x@y.z" {
		t.Errorf("EmailFromContext = %q, %v", e, ok)
	}
	if _, ok := EmailFromContext(context.Background()); ok {
		t.Error("no email expected on a bare context")
	}

	base := context.Background()
	if withIdentity(base, nil) != base {
		t.Error("nil claims must leave the context untouched")
	}
	vc := &validator.ValidatedClaims{CustomClaims: &CustomClaims{"k": "e@x.io"}}
	ctx = withIdentity(base, vc) // no subject: only the email is injected
	if _, ok := EmailFromContext(ctx); !ok || ctx.Value(rabbitmq.ContextKeyUser) != nil {
		t.Error("expected email without subject")
	}
	if ctx = withIdentity(base, &validator.ValidatedClaims{}); ctx.Value(rabbitmq.ContextKeyUser) != nil {
		t.Error("empty claims must not inject a user")
	}
}

type passthroughValidator struct{ claims any }

func (p passthroughValidator) ValidateToken(context.Context, string) (any, error) {
	return p.claims, nil
}

// EnsureValidToken falls back to the plain handler when the validator returns
// claims of an unexpected type (the middleware stored no ValidatedClaims).
func TestEnsureValidToken_FallbackWithoutValidatedClaims(t *testing.T) {
	h := EnsureValidToken(passthroughValidator{claims: "opaque"}, "d", "a")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	}))
	if rr := call(h, "x"); rr.Code != http.StatusTeapot {
		t.Errorf("fallback = %d", rr.Code)
	}
}
