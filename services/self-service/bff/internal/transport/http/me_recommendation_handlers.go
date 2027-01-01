package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"
)

const (
	// queryRecommendationPath is the TMF680 queryProductRecommendation resource of
	// services/recommendation.
	queryRecommendationPath = "/tmf-api/recommendationManagement/v4/queryProductRecommendation"

	// recommendationTimeout is short on purpose: the offers are a nicety on a page, so a slow
	// Recommendation service must not hold the page up (a timeout is "no recommendations").
	recommendationTimeout = 3 * time.Second
	// maxRecommendationBody bounds what is read back from the Recommendation service.
	maxRecommendationBody = 1 << 20
)

// RecommendationHandler serves the caller's own up-sell and cross-sell offers
// (GET /api/me/recommendations).
//
// The customer id is never read from the request: it is resolved from the verified email claim of
// the JWT (party, then customer) and is the only party sent to the Recommendation service, so a
// caller can only ever ask for their own offers. The TMF680 query API has no authentication yet
// (gap-025-recommendation-api-auth), so the BFF sends no credential; once the service validates
// bearer tokens the BFF gets a TokenSource here like its other backends. The service must stay
// reachable only from the BFF (a network policy).
//
// The offers are advisory: whatever goes wrong at the Recommendation service (unreachable, timeout,
// 502, 404, a reply that is not TMF680) is logged and answered as an empty list, never as a page
// error. Only a failure to identify the caller (401, or the customer lookup failing) is an error.
type RecommendationHandler struct {
	me      *MeHandler
	baseURL string
	client  *http.Client
}

// NewRecommendationHandler returns a RecommendationHandler that is off until Enable is called.
func NewRecommendationHandler(rpc RPCClient) *RecommendationHandler {
	return &RecommendationHandler{me: NewMeHandler(rpc), client: &http.Client{}}
}

// Enable sets the Recommendation service's base URL; empty leaves the route off.
func (h *RecommendationHandler) Enable(baseURL string) { h.baseURL = baseURL }

// RegisterRoutes registers the route when a Recommendation URL is configured. It is not in the
// public allowlist, so the auth middleware requires a valid JWT.
func (h *RecommendationHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.baseURL == "" {
		return
	}
	mux.HandleFunc("GET /api/me/recommendations", h.List)
}

// recommendationJSON is one offer as the browser gets it: the TMF680 recommendation item, cut to
// the fields the UI shows.
type recommendationJSON struct {
	ID                 string               `json:"id"`
	Priority           int                  `json:"priority"`
	ProductOffering    recommendationOffer  `json:"productOffering"`
	RecommendationType string               `json:"recommendationType"`
	ReasonCode         string               `json:"reasonCode"`
	Reason             string               `json:"reason"`
	RecurringPrice     *recommendationPrice `json:"recurringPrice,omitempty"`
}

type recommendationOffer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type recommendationPrice struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

// List answers GET /api/me/recommendations with {"recommendations": [...]}, empty when the caller
// has no customer yet or the Recommendation service cannot answer.
func (h *RecommendationHandler) List(w http.ResponseWriter, r *http.Request) {
	customerID, found, ok := h.me.resolveCallerCustomerIDCached(w, r)
	if !ok {
		return
	}
	items := []recommendationJSON{}
	if found {
		items = h.query(r.Context(), customerID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"recommendations": items})
}

// query asks the Recommendation service for the customer's offers; any failure is an empty list.
func (h *RecommendationHandler) query(ctx context.Context, customerID string) []recommendationJSON {
	items, err := h.fetch(ctx, customerID)
	if err != nil {
		slog.Warn("recommendation request failed; answering no recommendations", "error", err)
		return []recommendationJSON{}
	}
	return items
}

func (h *RecommendationHandler) fetch(ctx context.Context, customerID string) ([]recommendationJSON, error) {
	ctx, cancel := context.WithTimeout(ctx, recommendationTimeout)
	defer cancel()
	// Marshalling a map of strings cannot fail.
	payload, _ := json.Marshal(map[string]any{
		"relatedParty": []map[string]string{{"id": customerID, "role": customerRole}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+queryRecommendationPath, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRecommendationBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return nil, errors.New("recommendation answered " + resp.Status)
	}
	var res struct {
		Items []recommendationJSON `json:"recommendationItem"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, err
	}
	if res.Items == nil {
		res.Items = []recommendationJSON{}
	}
	return res.Items, nil
}
