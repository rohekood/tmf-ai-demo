// Package devissuer is a minimal OIDC token issuer for LOCAL DEVELOPMENT AND
// TESTS ONLY (docker compose profile "dev-auth", smoke runs, e2e). It serves OIDC
// discovery and a JWKS, and mints RS256 access tokens with any subject, roles and
// scopes, shaped like the Auth0 access tokens the BFF validates in production
// (same issuer/audience/JWKS validation path, same custom claim names).
//
// It has no authentication: anyone who can reach it can mint any token. It is
// never built into the production BFF image and must never be deployed; the BFF
// only trusts it when AUTH_ISSUER_MODE=local (see internal/config).
package devissuer

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultRolesClaimKey is the namespaced custom claim carrying the user's
	// roles, next to the email claim (see internal/auth EmailClaimKey).
	DefaultRolesClaimKey = "https://tmf.rohekood.com/roles"
	// DefaultCustomerClaimKey is the claim carrying the customer id a token was issued for, as
	// backend services read it (pkg/apiauth.DefaultCustomerClaimKey).
	DefaultCustomerClaimKey = "https://tmf.rohekood.com/customer_id"
	// DefaultEmailClaimKey matches the BFF's default EMAIL_CLAIM_KEY.
	DefaultEmailClaimKey = "https://tmf.rohekood.com/email"

	defaultTTL = time.Hour
	maxTTL     = 24 * time.Hour
	keyBits    = 2048
)

// Config configures the issuer. Issuer must equal the BFF's AUTH_ISSUER_URL
// (the JWT "iss" is compared as an exact string, trailing slash included).
type Config struct {
	Issuer        string // "iss" claim and base URL, e.g. http://token-issuer:9000/
	Audience      string // default "aud"; must equal the BFF's AUTH0_AUDIENCE
	RolesClaimKey string // defaults to DefaultRolesClaimKey
	EmailClaimKey string // defaults to DefaultEmailClaimKey
	// CustomerClaimKey defaults to DefaultCustomerClaimKey.
	CustomerClaimKey string
	// AllowedOrigins are the exact browser origins (e.g. http://localhost:5173) that
	// may call the issuer cross-origin (the SPA dev login). Empty = no CORS headers.
	AllowedOrigins []string
}

// Issuer signs tokens and serves discovery and JWKS.
type Issuer struct {
	cfg    Config
	signer crypto.Signer
	pub    *rsa.PublicKey
	kid    string
	now    func() time.Time
}

// generateKey is a variable so tests can force a key generation failure.
var generateKey = func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, keyBits) }

// New creates an Issuer with a fresh RSA key. The key lives in memory only:
// restart the issuer and the BFF together.
func New(cfg Config) (*Issuer, error) {
	key, err := generateKey()
	if err != nil {
		return nil, fmt.Errorf("generate signing key: %w", err)
	}
	return newIssuer(cfg, key, &key.PublicKey)
}

func newIssuer(cfg Config, signer crypto.Signer, pub *rsa.PublicKey) (*Issuer, error) {
	if cfg.Issuer == "" || cfg.Audience == "" {
		return nil, fmt.Errorf("issuer and audience are required")
	}
	if cfg.RolesClaimKey == "" {
		cfg.RolesClaimKey = DefaultRolesClaimKey
	}
	if cfg.CustomerClaimKey == "" {
		cfg.CustomerClaimKey = DefaultCustomerClaimKey
	}
	if cfg.EmailClaimKey == "" {
		cfg.EmailClaimKey = DefaultEmailClaimKey
	}
	sum := sha256.Sum256(pub.N.Bytes())
	return &Issuer{
		cfg:    cfg,
		signer: signer,
		pub:    pub,
		kid:    base64.RawURLEncoding.EncodeToString(sum[:8]),
		now:    time.Now,
	}, nil
}

// Handler serves GET /healthz, GET /.well-known/openid-configuration,
// GET /.well-known/jwks.json and POST /token (a JSON TokenRequest, or an OAuth2
// client_credentials form).
func (i *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /.well-known/openid-configuration", i.discovery)
	mux.HandleFunc("GET /.well-known/jwks.json", i.jwks)
	mux.HandleFunc("POST /token", i.token)
	return i.cors(mux)
}

// cors answers browser calls from the configured origins only (exact match, never
// "*"): the issuer signs for anyone, so a random web page must not be able to
// drive it from the developer's browser.
func (i *Issuer) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if len(i.cfg.AllowedOrigins) > 0 {
			// The response depends on Origin whether or not it is allowed, so a shared
			// cache must never serve an allowed-origin response to another origin.
			w.Header().Add("Vary", "Origin")
		}
		if origin != "" && slices.Contains(i.cfg.AllowedOrigins, origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			if r.Method == http.MethodOptions {
				h.Set("Access-Control-Allow-Methods", "POST, GET, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Content-Type")
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (i *Issuer) discovery(w http.ResponseWriter, _ *http.Request) {
	base := strings.TrimSuffix(i.cfg.Issuer, "/")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                i.cfg.Issuer,
		"jwks_uri":                              base + "/.well-known/jwks.json",
		"token_endpoint":                        base + "/token",
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"subject_types_supported":               []string{"public"},
		"response_types_supported":              []string{"token"},
	})
}

func (i *Issuer) jwks(w http.ResponseWriter, _ *http.Request) {
	e := big.NewInt(int64(i.pub.E))
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]string{{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": i.kid,
		"n":   base64.RawURLEncoding.EncodeToString(i.pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(e.Bytes()),
	}}})
}

// TokenRequest is the POST /token body. Only Sub is required.
type TokenRequest struct {
	Sub   string `json:"sub"`
	Email string `json:"email,omitempty"`
	// CustomerID is the customer the token is issued for (a customer token scoped to its own records).
	CustomerID string   `json:"customerId,omitempty"`
	Roles      []string `json:"roles,omitempty"`
	Scopes     []string `json:"scopes,omitempty"`
	Audience   string   `json:"audience,omitempty"`   // defaults to the configured audience
	ExpiresIn  int      `json:"expires_in,omitempty"` // seconds; default 3600, max 86400; negative mints an expired token
}

func (i *Issuer) token(w http.ResponseWriter, r *http.Request) {
	var req TokenRequest
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		// The OAuth2 client-credentials grant a calling service uses (the same request it sends
		// Auth0): the client_id becomes the subject, with no roles, and scope the granted scopes.
		var errBody map[string]string
		if req, errBody = clientCredentialsRequest(w, r); errBody != nil {
			writeJSON(w, http.StatusBadRequest, errBody)
			return
		}
	} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	if req.Sub == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sub is required"})
		return
	}
	tok, ttl, err := i.Mint(req)
	if err != nil {
		slog.Error("devissuer: failed to mint token", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to issue token"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"token_type":   "Bearer",
		"expires_in":   int(ttl.Seconds()),
	})
}

// clientCredentialsRequest reads an OAuth2 client_credentials form into a TokenRequest, or returns
// the error body to answer with.
func clientCredentialsRequest(w http.ResponseWriter, r *http.Request) (TokenRequest, map[string]string) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := r.ParseForm(); err != nil {
		return TokenRequest{}, map[string]string{"error": "invalid_request"}
	}
	if r.PostForm.Get("grant_type") != "client_credentials" {
		return TokenRequest{}, map[string]string{"error": "unsupported_grant_type"}
	}
	return TokenRequest{
		Sub:      r.PostForm.Get("client_id"),
		Scopes:   strings.Fields(r.PostForm.Get("scope")),
		Audience: r.PostForm.Get("audience"),
	}, nil
}

// Mint signs an access token for req and returns it with its lifetime.
func (i *Issuer) Mint(req TokenRequest) (string, time.Duration, error) {
	ttl := defaultTTL
	if req.ExpiresIn != 0 {
		ttl = min(time.Duration(req.ExpiresIn)*time.Second, maxTTL)
	}
	aud := req.Audience
	if aud == "" {
		aud = i.cfg.Audience
	}
	now := i.now().UTC()
	claims := map[string]any{
		"iss":   i.cfg.Issuer,
		"sub":   req.Sub,
		"aud":   []string{aud},
		"iat":   now.Unix(),
		"exp":   now.Add(ttl).Unix(),
		"scope": strings.Join(req.Scopes, " "),
		// Auth0 RBAC also exposes granted scopes as "permissions".
		"permissions":       nonNil(req.Scopes),
		i.cfg.RolesClaimKey: nonNil(req.Roles),
	}
	if req.Email != "" {
		claims[i.cfg.EmailClaimKey] = req.Email
	}
	if req.CustomerID != "" {
		claims[i.cfg.CustomerClaimKey] = req.CustomerID
	}

	// json.Marshal cannot fail here: only strings, string slices and integers.
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": i.kid})
	body, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := i.signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return "", 0, fmt.Errorf("sign token: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), ttl, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
