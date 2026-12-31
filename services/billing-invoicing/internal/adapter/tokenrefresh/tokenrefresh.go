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

// Invalidator is a Source that can drop a token it handed out, once and only while that token is
// still the current one; Renewing is one.
type Invalidator interface {
	Source
	// TokenFor returns the token and a handle on the credential it came from.
	TokenFor(ctx context.Context) (string, Handle, error)
	// Invalidate drops the credential the handle names, unless it was already replaced.
	Invalidate(h Handle)
}

// Handle names the credential a token came from.
type Handle uint64

// Renewing is a Source over a source made by fresh, replaced by a new one (with nothing cached) on
// Invalidate. It is safe for concurrent use. The replacement is compare-and-swap: of a burst of 401s
// for the same token only the first replaces the credential, and the others (and a late 401 for a
// token that is already replaced) use the new one, whose own lock makes it one fetch.
type Renewing struct {
	fresh func() Source
	mu    sync.Mutex
	cur   Source
	gen   Handle
}

// New returns a Renewing source that makes its sources with fresh.
func New(fresh func() Source) *Renewing {
	return &Renewing{fresh: fresh, cur: fresh()}
}

// Token returns the token of the current source.
func (r *Renewing) Token(ctx context.Context) (string, error) {
	tok, _, err := r.TokenFor(ctx)
	return tok, err
}

// TokenFor returns the token of the current source and the handle of that source.
func (r *Renewing) TokenFor(ctx context.Context) (string, Handle, error) {
	r.mu.Lock()
	cur, gen := r.cur, r.gen
	r.mu.Unlock()
	tok, err := cur.Token(ctx)
	return tok, gen, err
}

// Invalidate drops the cached token the handle names: the next Token asks the issuer for a new one.
// When the credential was already replaced since, nothing happens.
func (r *Renewing) Invalidate(h Handle) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h != r.gen {
		return
	}
	r.gen++
	r.cur = r.fresh()
}

// Do sends the request build makes with a bearer token of tokens (build receives the token and
// returns a new request each call, so a body is read afresh). When the service answers 401 and the
// tokens can be invalidated, the token is dropped and the request is sent once more with a new one;
// a 401 means the request was not processed, so repeating even a POST is safe. who names the
// service in a token error.
func Do(ctx context.Context, client *http.Client, tokens Source, who string, build func(token string) (*http.Request, error)) (*http.Response, error) {
	inv, _ := tokens.(Invalidator)
	resp, h, err := send(ctx, client, tokens, inv, who, build)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || inv == nil {
		return resp, err
	}
	_ = resp.Body.Close()
	inv.Invalidate(h)
	resp, _, err = send(ctx, client, tokens, inv, who, build)
	return resp, err
}

func send(ctx context.Context, client *http.Client, tokens Source, inv Invalidator, who string, build func(string) (*http.Request, error)) (*http.Response, Handle, error) {
	var tok string
	var h Handle
	var err error
	if inv != nil {
		tok, h, err = inv.TokenFor(ctx)
	} else {
		tok, err = tokens.Token(ctx)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("no token for %s: %w", who, err)
	}
	req, err := build(tok)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	return resp, h, err
}
