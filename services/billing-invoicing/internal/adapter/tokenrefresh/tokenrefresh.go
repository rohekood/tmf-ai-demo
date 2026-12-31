// Package tokenrefresh lets the clients of the services Billing calls as itself drop a token the
// service refused: apiauth.ClientCredentials keeps a token until shortly before its expiry, so a
// token that was revoked or rotated at the issuer would fail every call until then.
package tokenrefresh

import (
	"context"
	"fmt"
	"net/http"
	"sync"
)

// Source supplies an access token.
type Source interface {
	Token(ctx context.Context) (string, error)
}

// Invalidator is a Source that can drop the token it holds; Renewing is one.
type Invalidator interface {
	Source
	Invalidate()
}

// Renewing is a Source over a source made by fresh, replaced by a new one (with nothing cached) on
// Invalidate. It is safe for concurrent use.
type Renewing struct {
	fresh func() Source
	mu    sync.Mutex
	cur   Source
}

// New returns a Renewing source that makes its sources with fresh.
func New(fresh func() Source) *Renewing {
	return &Renewing{fresh: fresh, cur: fresh()}
}

// Token returns the token of the current source.
func (r *Renewing) Token(ctx context.Context) (string, error) {
	r.mu.Lock()
	cur := r.cur
	r.mu.Unlock()
	return cur.Token(ctx)
}

// Invalidate drops the cached token: the next Token asks the issuer for a new one.
func (r *Renewing) Invalidate() {
	r.mu.Lock()
	r.cur = r.fresh()
	r.mu.Unlock()
}

// Do sends the request build makes with a bearer token of tokens (build receives the token and
// returns a new request each call, so a body is read afresh). When the service answers 401 and the
// tokens can be invalidated, the token is dropped and the request is sent once more with a new one;
// a 401 means the request was not processed, so repeating even a POST is safe. who names the
// service in a token error.
func Do(ctx context.Context, client *http.Client, tokens Source, who string, build func(token string) (*http.Request, error)) (*http.Response, error) {
	resp, err := send(ctx, client, tokens, who, build)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	inv, ok := tokens.(Invalidator)
	if !ok {
		return resp, nil
	}
	_ = resp.Body.Close()
	inv.Invalidate()
	return send(ctx, client, tokens, who, build)
}

func send(ctx context.Context, client *http.Client, tokens Source, who string, build func(string) (*http.Request, error)) (*http.Response, error) {
	tok, err := tokens.Token(ctx)
	if err != nil {
		return nil, fmt.Errorf("no token for %s: %w", who, err)
	}
	req, err := build(tok)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}
