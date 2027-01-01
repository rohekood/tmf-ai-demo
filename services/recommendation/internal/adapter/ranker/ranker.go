// Package ranker holds the adapters of the Ranker port: the rule-order default, a deterministic
// mock, and an HTTP adapter for an external ranking model (contract:
// docs/interfaces/external/recommendation-ranker.md).
package ranker

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/core/ports"
)

var (
	_ ports.Ranker = RuleOrder{}
	_ ports.Ranker = Mock{}
	_ ports.Ranker = (*HTTP)(nil)
)

// RuleOrder keeps the order the rules produced. It is the default ranker.
type RuleOrder struct{}

// Rank returns the candidates' ids in the order given.
func (RuleOrder) Rank(_ context.Context, req domain.RankRequest) ([]string, error) {
	return ids(req.Candidates), nil
}

// Mock is a deterministic test double of a ranking model: dearest first within a currency
// (currencies alphabetical), ties by id. It differs from the rule order on purpose so a test
// can see the ranker was used. Test and staging only.
type Mock struct{}

// Rank orders by currency, then price descending, then id.
func (Mock) Rank(_ context.Context, req domain.RankRequest) ([]string, error) {
	c := slices.Clone(req.Candidates)
	slices.SortFunc(c, func(a, b domain.RankCandidate) int {
		return cmp.Or(strings.Compare(a.Currency, b.Currency), cmp.Compare(b.Price, a.Price), strings.Compare(a.ID, b.ID))
	})
	return ids(c), nil
}

func ids(c []domain.RankCandidate) []string {
	out := make([]string, len(c))
	for i, x := range c {
		out[i] = x.ID
	}
	return out
}

// maxResponse bounds the answer read from the provider.
const maxResponse = 1 << 20

// HTTP calls an external ranking service: POST the request as JSON, read {"ranking": [ids]}.
// The API key, when set, is sent as a bearer token.
type HTTP struct {
	url    string
	apiKey string
	client *http.Client
}

// NewHTTP returns the adapter for the provider at url. The client's timeout (and the request
// context) bound a call.
func NewHTTP(url, apiKey string, client *http.Client) *HTTP {
	return &HTTP{url: url, apiKey: apiKey, client: client}
}

type wireCandidate struct {
	ID         string   `json:"id"`
	Categories []string `json:"categories"`
	Type       string   `json:"type"`
	Rule       string   `json:"rule"`
	Price      float64  `json:"price"`
	Currency   string   `json:"currency"`
}

type wireRequest struct {
	Tier           string          `json:"tier"`
	HeldCategories []string        `json:"heldCategories"`
	Candidates     []wireCandidate `json:"candidates"`
}

type wireResponse struct {
	Ranking []string `json:"ranking"`
}

// Rank asks the provider for the order.
func (h *HTTP) Rank(ctx context.Context, req domain.RankRequest) ([]string, error) {
	w := wireRequest{Tier: req.Tier, HeldCategories: nonNil(req.HeldCategories), Candidates: make([]wireCandidate, len(req.Candidates))}
	for i, c := range req.Candidates {
		w.Candidates[i] = wireCandidate{c.ID, nonNil(c.Categories), c.Type, c.Rule, c.Price, c.Currency}
	}
	body, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	if h.apiKey != "" {
		r.Header.Set("Authorization", "Bearer "+h.apiKey)
	}
	resp, err := h.client.Do(r)
	if err != nil {
		return nil, fmt.Errorf("ranker request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		// Read (a bounded amount of) the error body so the connection goes back to the pool.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
		return nil, fmt.Errorf("ranker answered HTTP %d", resp.StatusCode)
	}
	var out wireResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&out); err != nil {
		return nil, fmt.Errorf("ranker answer: %w", err)
	}
	if out.Ranking == nil {
		return nil, errors.New("ranker answer has no ranking")
	}
	return out.Ranking, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
