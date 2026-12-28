package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
)

const (
	// cancelProductOrderPath is the TMF622 CancelProductOrder collection of services/order-management.
	cancelProductOrderPath = "/tmf-api/productOrderingManagement/v4/cancelProductOrder"
	// customerCancelReason is the cancellationReason sent for a cancel the customer asked for.
	customerCancelReason = "Cancelled by the customer"

	// orderNotCancellableMessage is the client-safe text of a 409: Order Management's own reason names
	// internal states (service order, installation), so it is logged, not relayed.
	orderNotCancellableMessage = "This order can no longer be cancelled. An order that is already being fulfilled or installed, or that ends a product, cannot be taken back."
)

// SetCancelTokenSource sets the service credential presented to Order Management for the cancel
// (scope order:cancel:any); without one the cancel is refused by Order Management.
func (h *MeOrderHandler) SetCancelTokenSource(ts TokenSource) { h.cancelTokens = ts }

// orderCancelled is the answer of a cancel: the order and its new state.
type orderCancelled struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

// Cancel answers POST /api/me/orders/{id}/cancel: the caller cancels their own order.
//
// The order is read first and cancelled only when its customer relatedParty is the caller's customer
// (resolved from the verified email claim, never from the request); another customer's order, an
// unowned one, an unknown id and a caller with no customer all answer the same 404. Order Management
// is then asked (TMF622 cancelProductOrder) as the BFF itself, with the order:cancel:any credential.
// It answers 409 for an order that cannot be taken back (fulfilled, installed, held, or a termination
// order); that is relayed as a 409 with a fixed message. Anything else it answers is a 502.
func (h *MeOrderHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	parsed, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeBadRequest(w, "id must be a UUID")
		return
	}
	id := parsed.String()
	customerID, found, ok := h.me.resolveCallerCustomerID(w, r)
	if !ok {
		return
	}
	if !found {
		writeOrderNotFound(w)
		return
	}
	body, status, err := h.fetch(r.Context(), id)
	if err != nil {
		writeOrderUpstreamFailure(w, err)
		return
	}
	switch {
	case status == http.StatusNotFound:
		writeOrderNotFound(w)
		return
	case status != http.StatusOK:
		writeOrderUpstreamFailure(w, errors.New("order management answered "+http.StatusText(status)))
		return
	case !orderOwnedBy(body, customerID):
		writeOrderNotFound(w)
		return
	}

	reply, status, err := h.requestCancel(r.Context(), id)
	if err != nil {
		writeOrderCancelFailure(w, err)
		return
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		writeJSON(w, http.StatusOK, orderCancelled{ID: id, State: "cancelled"})
	case http.StatusNotFound:
		writeOrderNotFound(w)
	case http.StatusConflict:
		cid := uuid.New().String()
		slog.Info("order cancel refused by order management", "correlation_id", cid, "order_id", id, "reply", string(reply))
		writeJSON(w, http.StatusConflict, rpcFailureBody{Error: orderNotCancellableMessage, CorrelationID: cid})
	default:
		writeOrderCancelFailure(w, errors.New("order management answered "+http.StatusText(status)))
	}
}

// requestCancel POSTs the TMF622 CancelProductOrder_Create for the order and returns the reply body
// (bounded) and status.
func (h *MeOrderHandler) requestCancel(ctx context.Context, id string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, orderReadTimeout)
	defer cancel()
	// A map of strings always marshals.
	payload, _ := json.Marshal(map[string]any{
		"productOrder":       map[string]string{"id": id},
		"cancellationReason": customerCancelReason,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.baseURL+cancelProductOrderPath, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.cancelTokens != nil {
		token, err := h.cancelTokens.Token(ctx)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOrderBody))
	return body, resp.StatusCode, err
}

func writeOrderCancelFailure(w http.ResponseWriter, err error) {
	id := uuid.New().String()
	slog.Error("order management cancel failed", "correlation_id", id, "error", err)
	writeJSON(w, http.StatusBadGateway, rpcFailureBody{Error: "Failed to cancel the order. Reference: " + id, CorrelationID: id})
}
