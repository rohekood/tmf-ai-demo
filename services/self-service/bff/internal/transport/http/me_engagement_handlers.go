package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

const (
	// engagementMessagePath is the TMF681 CommunicationMessage collection of
	// services/customer-engagement.
	engagementMessagePath = "/tmf-api/communicationManagement/v4/communicationMessage"
	// engagementAccountPath is the TMF658 LoyaltyAccount collection of services/customer-engagement.
	engagementAccountPath = "/tmf-api/loyaltyManagement/v4/loyaltyAccount"
	// engagementReceiverFilter and engagementPartyFilter are the TMF query parameters that scope the
	// two collections to one customer.
	engagementReceiverFilter = "receiver.id"
	engagementPartyFilter    = "relatedParty.id"

	engagementTimeout = 10 * time.Second
	// maxEngagementBody bounds what is read back from Customer Engagement.
	maxEngagementBody = 4 << 20
)

// EngagementHandler serves the caller's own notifications and loyalty points balance
// (GET /api/me/notifications and GET /api/me/loyalty).
//
// Customer Engagement authenticates its callers (a bearer token, scope-checked): the BFF reads as
// itself, with its own service credential (SetTokenSource) holding communication:read:any and
// loyalty:read:any, because the caller's token carries no customer id for Customer Engagement to
// scope by. So this handler is the customer-scoping point. The customer id is never read from the
// request: it is resolved from the verified email claim of the JWT (party, then customer) and is
// the only customer sent upstream (receiver.id / relatedParty.id), so a caller can read only their
// own records; whatever the caller puts in the query string besides offset and limit is dropped.
type EngagementHandler struct {
	me      *MeHandler
	baseURL string
	client  *http.Client
	tokens  TokenSource
}

// NewEngagementHandler returns an EngagementHandler that is off until Enable is called.
func NewEngagementHandler(rpc RPCClient) *EngagementHandler {
	return &EngagementHandler{me: NewMeHandler(rpc), client: &http.Client{}}
}

// Enable sets Customer Engagement's base URL; empty leaves the routes off.
func (h *EngagementHandler) Enable(baseURL string) { h.baseURL = baseURL }

// SetTokenSource sets the service credential presented to Customer Engagement; without one the
// BFF fails closed: the reads answer 502 and nothing is sent to Customer Engagement.
func (h *EngagementHandler) SetTokenSource(ts TokenSource) { h.tokens = ts }

// RegisterRoutes registers the routes when a Customer Engagement URL is configured. They are not
// in the public allowlist, so the auth middleware requires a valid JWT.
func (h *EngagementHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.baseURL == "" {
		return
	}
	mux.HandleFunc("GET /api/me/notifications", h.Notifications)
	mux.HandleFunc("GET /api/me/loyalty", h.Loyalty)
}

// notificationJSON is one TMF681 message as the browser gets it, cut to the fields the UI shows
// (no receiver, no sender, no order or bill ids).
type notificationJSON struct {
	ID          string  `json:"id"`
	MessageType string  `json:"messageType"`
	State       string  `json:"state"`
	Subject     string  `json:"subject"`
	Content     string  `json:"content"`
	SendTime    *string `json:"sendTime,omitempty"`
	CreatedDate string  `json:"createdDate"`
}

// loyaltyAccountJSON is the caller's TMF658 account as the browser gets it.
type loyaltyAccountJSON struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Balance struct {
		Amount int64  `json:"amount"`
		Unit   string `json:"unit"`
	} `json:"balance"`
	LastUpdate string `json:"lastUpdate"`
}

// Notifications answers GET /api/me/notifications with {"notifications": [...]}, newest first
// (the service's order); offset and limit pass through. The total is in X-Total-Count.
func (h *EngagementHandler) Notifications(w http.ResponseWriter, r *http.Request) {
	customerID, found, ok := h.me.resolveCallerCustomerID(w, r)
	if !ok {
		return
	}
	if !found { // not provisioned yet: no customer, so no notifications
		w.Header().Set("X-Total-Count", "0")
		writeJSON(w, http.StatusOK, map[string]any{"notifications": []notificationJSON{}})
		return
	}
	q := url.Values{engagementReceiverFilter: {customerID}}
	for _, k := range []string{"offset", "limit"} {
		if v, present := r.URL.Query()[k]; present {
			q[k] = v
		}
	}
	body, total, status, err := h.get(r.Context(), engagementMessagePath+"?"+q.Encode())
	if err != nil {
		writeEngagementFailure(w, status, err)
		return
	}
	items := []notificationJSON{}
	if err := json.Unmarshal(body, &items); err != nil {
		writeEngagementFailure(w, http.StatusBadGateway, err)
		return
	}
	if total != "" {
		w.Header().Set("X-Total-Count", total)
	}
	writeJSON(w, http.StatusOK, map[string]any{"notifications": items})
}

// Loyalty answers GET /api/me/loyalty with {"account": {...}}, or {"account": null} when the
// customer has no points account yet (it is opened by their first accrual).
func (h *EngagementHandler) Loyalty(w http.ResponseWriter, r *http.Request) {
	customerID, found, ok := h.me.resolveCallerCustomerID(w, r)
	if !ok {
		return
	}
	if !found {
		writeJSON(w, http.StatusOK, map[string]any{"account": nil})
		return
	}
	q := url.Values{engagementPartyFilter: {customerID}}
	body, _, status, err := h.get(r.Context(), engagementAccountPath+"?"+q.Encode())
	if err != nil {
		writeEngagementFailure(w, status, err)
		return
	}
	var accounts []loyaltyAccountJSON
	if err := json.Unmarshal(body, &accounts); err != nil {
		writeEngagementFailure(w, http.StatusBadGateway, err)
		return
	}
	if len(accounts) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"account": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"account": accounts[0]})
}

// get GETs pathAndQuery from Customer Engagement with the service token and returns the body and
// the upstream X-Total-Count. Only a 200 is success; the upstream text is never relayed.
func (h *EngagementHandler) get(ctx context.Context, pathAndQuery string) (body []byte, total string, status int, err error) {
	ctx, cancel := context.WithTimeout(ctx, engagementTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+pathAndQuery, nil)
	if err != nil {
		return nil, "", http.StatusBadGateway, err
	}
	if err := setBearer(ctx, req, h.tokens); err != nil {
		return nil, "", http.StatusBadGateway, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, "", http.StatusBadGateway, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxEngagementBody))
	if err != nil {
		return nil, "", http.StatusBadGateway, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return body, resp.Header.Get("X-Total-Count"), http.StatusOK, nil
	case http.StatusBadRequest:
		return nil, "", http.StatusBadRequest, errors.New("customer engagement refused the paging parameters")
	default:
		return nil, "", http.StatusBadGateway, errors.New("customer engagement answered " + resp.Status)
	}
}

func writeEngagementFailure(w http.ResponseWriter, status int, err error) {
	if status == http.StatusBadRequest {
		writeBadRequest(w, "Invalid paging parameters")
		return
	}
	id := uuid.New().String()
	slog.Error("customer engagement request failed", "correlation_id", id, "error", err)
	writeJSON(w, http.StatusBadGateway, rpcFailureBody{Error: "Failed to read notifications. Reference: " + id, CorrelationID: id})
}
