// Package apiauth is how a backend service authenticates its REST API: it validates the bearer
// JWT (RS256 signature against the issuer's JWKS, issuer, audience, expiry), turns the token into a
// Principal (subject, scopes, customer) and hands it to the handlers through the request context.
// The service decides what each scope allows; this package only establishes who is calling and
// with which scopes, and fails closed: a request without a valid token never reaches the handler.
//
// The token is the one the BFF validates (the same Auth0 tenant or, for local development and
// tests only, the dev-auth token issuer), so a service accepts exactly the tokens the platform
// issues. A calling service (the BFF) gets its own token with the OAuth2 client-credentials
// grant: see ClientCredentials. The scope and claim names are in docs/architecture/API_AUTH.md.
package apiauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/jwks"
	"github.com/auth0/go-jwt-middleware/v2/validator"
)

const (
	// DefaultCustomerClaimKey is the namespaced claim that carries the id of the customer a token
	// was issued for (the customer-management customer id: the relatedParty id of that customer's
	// orders and products). The identity provider adds it, next to the email claim.
	DefaultCustomerClaimKey = "https://tmf.rohekood.com/customer_id"

	// EnvIssuerURL, EnvAudience and EnvCustomerClaimKey name the settings ConfigFromEnv reads.
	EnvIssuerURL        = "AUTH_ISSUER_URL"
	EnvAudience         = "AUTH_AUDIENCE"
	EnvCustomerClaimKey = "CUSTOMER_ID_CLAIM_KEY"

	jwksCacheTTL = 5 * time.Minute
	clockSkew    = time.Minute
)

// Config says which tokens a service accepts.
type Config struct {
	// IssuerURL is the token issuer: the exact "iss" value (trailing slash included), whose
	// /.well-known/openid-configuration names the JWKS. https only in production.
	IssuerURL string
	// Audience is the API identifier the token must be issued for.
	Audience string
	// CustomerClaimKey is the claim carrying the customer id; DefaultCustomerClaimKey when empty.
	CustomerClaimKey string
}

// ConfigFromEnv reads the settings from the environment and refuses an incomplete or unsafe one,
// so a service whose auth is not configured does not start (and so never serves unauthenticated).
// A plain-http issuer is the dev-auth token issuer: it is refused in Kubernetes
// (KUBERNETES_SERVICE_HOST set) and when APP_ENV is production or prod.
func ConfigFromEnv(getEnv func(string) string) (Config, error) {
	cfg := Config{
		IssuerURL:        getEnv(EnvIssuerURL),
		Audience:         getEnv(EnvAudience),
		CustomerClaimKey: getEnv(EnvCustomerClaimKey),
	}
	if cfg.CustomerClaimKey == "" {
		cfg.CustomerClaimKey = DefaultCustomerClaimKey
	}
	if cfg.IssuerURL == "" {
		return Config{}, fmt.Errorf("%s environment variable is required", EnvIssuerURL)
	}
	if cfg.Audience == "" {
		return Config{}, fmt.Errorf("%s environment variable is required", EnvAudience)
	}
	u, err := url.Parse(cfg.IssuerURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return Config{}, fmt.Errorf("%s %q must be an absolute http(s) URL", EnvIssuerURL, cfg.IssuerURL)
	}
	if u.Scheme == "http" {
		if getEnv("KUBERNETES_SERVICE_HOST") != "" {
			return Config{}, fmt.Errorf("%s %q is refused: a plain-http (local) issuer must not run in Kubernetes", EnvIssuerURL, cfg.IssuerURL)
		}
		if env := strings.ToLower(getEnv("APP_ENV")); env == "production" || env == "prod" {
			return Config{}, fmt.Errorf("%s %q is refused: a plain-http (local) issuer must not run with APP_ENV=%s", EnvIssuerURL, cfg.IssuerURL, env)
		}
	}
	return cfg, nil
}

// FromEnv is ConfigFromEnv followed by New: the Authenticator a service's main builds, or the
// reason the service must not start.
func FromEnv(getEnv func(string) string) (Authenticator, error) {
	cfg, err := ConfigFromEnv(getEnv)
	if err != nil {
		return nil, err
	}
	return New(cfg)
}

// Principal is the caller a valid token identifies.
type Principal struct {
	// Subject is the token's sub: the user, or the client id of a calling service.
	Subject string
	// Scopes are the token's scopes: the union of the space-separated "scope" claim and the
	// "permissions" array (Auth0 RBAC).
	Scopes []string
	// CustomerID is the customer the token was issued for; empty for an operator or a service.
	CustomerID string
}

// HasScope reports whether the token carries scope.
func (p Principal) HasScope(scope string) bool { return slices.Contains(p.Scopes, scope) }

type principalKey struct{}

// WithPrincipal returns ctx carrying p.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the caller the Middleware authenticated; false when there is none.
func PrincipalFrom(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Authenticator turns a bearer token into the Principal it identifies, or an error when the token
// is not valid.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (Principal, error)
}

// claims captures the token's custom claims as a map, so the customer claim can be read under its
// configured, namespaced key. It implements validator.CustomClaims.
type claims map[string]any

func (claims) Validate(context.Context) error { return nil }

type jwtAuthenticator struct {
	v         *validator.Validator
	customerK string
}

// New returns the Authenticator for cfg: tokens are RS256, verified against the issuer's JWKS
// (discovered from its OIDC configuration and cached), with the issuer, audience and expiry checked.
func New(cfg Config) (Authenticator, error) {
	if cfg.IssuerURL == "" || cfg.Audience == "" {
		return nil, errors.New("apiauth: an issuer URL and an audience are required")
	}
	issuer, err := url.Parse(cfg.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("apiauth: invalid issuer URL: %w", err)
	}
	key := cfg.CustomerClaimKey
	if key == "" {
		key = DefaultCustomerClaimKey
	}
	// validator.New fails only for a nil key function, an unsupported algorithm or an empty issuer
	// or audience, none of which can happen here.
	v, _ := validator.New(
		jwks.NewCachingProvider(issuer, jwksCacheTTL).KeyFunc,
		validator.RS256,
		issuer.String(),
		[]string{cfg.Audience},
		validator.WithAllowedClockSkew(clockSkew),
		validator.WithCustomClaims(func() validator.CustomClaims { return &claims{} }),
	)
	return &jwtAuthenticator{v: v, customerK: key}, nil
}

func (a *jwtAuthenticator) Authenticate(ctx context.Context, token string) (Principal, error) {
	out, err := a.v.ValidateToken(ctx, token)
	if err != nil {
		return Principal{}, err
	}
	vc, ok := out.(*validator.ValidatedClaims)
	if !ok || vc.RegisteredClaims.Subject == "" {
		return Principal{}, errors.New("token has no subject")
	}
	p := Principal{Subject: vc.RegisteredClaims.Subject}
	if cc, ok := vc.CustomClaims.(*claims); ok {
		p.Scopes = scopesOf(*cc)
		p.CustomerID, _ = (*cc)[a.customerK].(string)
	}
	return p, nil
}

// scopesOf merges the "scope" string and the "permissions" array, without duplicates.
func scopesOf(c claims) []string {
	var scopes []string
	add := func(s string) {
		if s != "" && !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	if s, ok := c["scope"].(string); ok {
		for _, f := range strings.Fields(s) {
			add(f)
		}
	}
	if list, ok := c["permissions"].([]any); ok {
		for _, e := range list {
			if s, ok := e.(string); ok {
				add(s)
			}
		}
	}
	return scopes
}

// Middleware authenticates every request: a request with no bearer token, or a token a does not
// accept, is answered 401 (with WWW-Authenticate) and never reaches next; otherwise the Principal
// is on the request context (PrincipalFrom). The answer is the same for every reason, so it does
// not help a caller probe the token rules.
func Middleware(a Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token, ok := bearer(r)
			if ok {
				if p, err := a.Authenticate(r.Context(), token); err == nil {
					next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
					return
				}
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="invalid_token"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthorized","reason":"a valid bearer token is required"}` + "\n"))
		})
	}
}

// bearer returns the token of an "Authorization: Bearer <token>" header.
func bearer(r *http.Request) (string, bool) {
	scheme, token, found := strings.Cut(r.Header.Get("Authorization"), " ")
	token = strings.TrimSpace(token)
	return token, found && strings.EqualFold(scheme, "Bearer") && token != ""
}
