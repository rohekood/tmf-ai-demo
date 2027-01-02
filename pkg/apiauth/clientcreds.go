package apiauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// tokenRefreshMargin is how long before its expiry a cached token is replaced.
const tokenRefreshMargin = 30 * time.Second

// maxTokenBody bounds the token endpoint's answer.
const maxTokenBody = 1 << 20

// ClientCredentials is the token source of a calling service: the OAuth2 client-credentials grant
// (Auth0 machine-to-machine, or the dev-auth issuer), cached until shortly before it expires.
// It is safe for concurrent use.
type ClientCredentials struct {
	// TokenURL is the issuer's token endpoint (Auth0: https://<domain>/oauth/token).
	TokenURL string
	// ClientID and ClientSecret identify the calling service; the secret may be empty for the
	// unauthenticated dev-auth issuer.
	ClientID, ClientSecret string
	// Audience is the API the token is for; Scope the space-separated scopes asked for.
	Audience, Scope string
	// Client is the HTTP client; a client with a 10 s timeout when nil.
	Client *http.Client

	now    func() time.Time
	mu     sync.Mutex
	token  string
	expiry time.Time
}

// Token returns a valid access token, asking the issuer for a new one when the cached token is
// missing or about to expire. A failure is returned, never an empty token.
func (c *ClientCredentials) Token(ctx context.Context) (string, error) {
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	c.mu.Lock()
	if c.token != "" && now().Add(tokenRefreshMargin).Before(c.expiry) {
		token := c.token
		c.mu.Unlock()
		return token, nil
	}
	c.mu.Unlock()
	// The fetch runs outside the lock, so callers never queue behind a slow issuer (each waits on
	// its own request and context). Callers that find the cache stale at the same moment each
	// fetch once; the later-expiring token is the one kept.
	token, ttl, err := c.fetch(ctx)
	if err != nil {
		return "", err
	}
	expiry := now().Add(ttl)
	c.mu.Lock()
	if expiry.After(c.expiry) {
		c.token, c.expiry = token, expiry
	}
	c.mu.Unlock()
	return token, nil
}

func (c *ClientCredentials) fetch(ctx context.Context) (string, time.Duration, error) {
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {c.ClientID}}
	if c.ClientSecret != "" {
		form.Set("client_secret", c.ClientSecret)
	}
	if c.Audience != "" {
		form.Set("audience", c.Audience)
	}
	if c.Scope != "" {
		form.Set("scope", c.Scope)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, fmt.Errorf("token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if err != nil {
		return "", 0, fmt.Errorf("token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("token endpoint answered %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", 0, fmt.Errorf("token response: %w", err)
	}
	if out.AccessToken == "" || out.ExpiresIn <= 0 {
		return "", 0, errors.New("token response has no access_token or expires_in")
	}
	return out.AccessToken, time.Duration(out.ExpiresIn) * time.Second, nil
}
