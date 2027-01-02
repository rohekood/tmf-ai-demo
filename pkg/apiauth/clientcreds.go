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
	flight *tokenFlight
}

// tokenFlight is one token fetch shared by every caller that found the cache stale meanwhile.
// token and err are written before done is closed and only read after.
type tokenFlight struct {
	done  chan struct{}
	token string
	err   error
}

// fetchTimeout bounds a shared token fetch, which runs detached from any caller's context.
var fetchTimeout = 30 * time.Second

// Token returns a valid access token, asking the issuer for a new one when the cached token is
// missing or about to expire. A failure is returned, never an empty token.
//
// Callers that find the cache stale at the same time share one issuer request. That request runs
// without the mutex held and on a context detached from the callers (values kept, cancellation
// dropped, bounded by fetchTimeout), so a slow issuer never queues callers behind a lock, and the
// first caller giving up does not fail the others. Each caller waits on its own ctx: a cancelled
// caller returns at once while the fetch carries on for the rest. Only a successful fetch is
// cached; an error is handed to the callers that waited on it and never stored.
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
	f := c.flight
	if f == nil {
		f = &tokenFlight{done: make(chan struct{})}
		c.flight = f
		go c.refresh(context.WithoutCancel(ctx), f, now)
	}
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.token, f.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// refresh performs the shared fetch for f, stores a success in the cache, and releases the waiters.
// There is at most one flight at a time and it is cleared under the same lock that stores its
// token, so a result always replaces an older cached token.
func (c *ClientCredentials) refresh(ctx context.Context, f *tokenFlight, now func() time.Time) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	token, ttl, err := c.fetch(ctx)
	c.mu.Lock()
	if err == nil {
		c.token, c.expiry = token, now().Add(ttl)
	}
	c.flight = nil
	c.mu.Unlock()
	f.token, f.err = token, err
	close(f.done)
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
