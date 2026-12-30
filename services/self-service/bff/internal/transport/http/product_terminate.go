package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/google/uuid"
)

const (
	// customerTerminateNote is the note on the termination order for an end the customer asked for.
	customerTerminateNote = "Ended by the customer"
	// productStatusTerminated is the TMF637 status of an ended product.
	productStatusTerminated = "terminated"

	// productNotTerminableMessage is the client-safe text of a 409 from Order Management: its own
	// reason names internal orders and states, so it is logged, not relayed.
	productNotTerminableMessage = "This product cannot be ended right now. It may still be being set up or installed, or it is already being ended. Try again when it is active."
	// productAlreadyTerminatedMessage answers a product Product Inventory already shows as ended.
	productAlreadyTerminatedMessage = "This product has already ended."
	// productTerminationOffMessage answers a deployment where Order Management cannot end products.
	productTerminationOffMessage = "Ending a product is not available at the moment."
)

// EnableTermination points POST /api/me/products/{id}/terminate at Order Management's base URL;
// empty keeps the route off. The route also needs Product Inventory (Enable), for the ownership check.
func (h *ProductHandler) EnableTermination(orderManagementURL string) {
	h.orderURL = orderManagementURL
}

// SetTerminationTokenSource sets the service credential presented to Order Management to end a
// product (scope order:create:any); without one Order Management refuses the call.
func (h *ProductHandler) SetTerminationTokenSource(ts TokenSource) { h.terminateTokens = ts }

// productTerminated is the answer of a termination: the product and the termination order that
// ends it. Product Inventory marks the product terminated when it consumes the order's event, a
// moment later, so the caller may still read it as active for a short while.
type productTerminated struct {
	ID      string `json:"id"`
	OrderID string `json:"orderId"`
	State   string `json:"state"`
}

// Terminate answers POST /api/me/products/{id}/terminate: the caller ends their own product.
//
// The product is read from Product Inventory scoped to the caller's customer (resolved from the
// verified email claim, never from the request); another customer's product, an unknown id and a
// caller with no customer all answer the same 404. Order Management is then asked (TMF622
// productOrder with a delete item) as the BFF itself, with the order:create:any credential, which
// is why the ownership check above must come first. A product that is already ended, or that Order
// Management refuses with 409 (the sale is still being fulfilled, another termination claimed it),
// is a 409 with a fixed message; 501 (Order Management cannot end products) is a 501; anything
// else is a 502 with a correlation id.
func (h *ProductHandler) Terminate(w http.ResponseWriter, r *http.Request) {
	parsed, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeBadRequest(w, "id must be a UUID")
		return
	}
	id := parsed.String()
	customerID, found, ok := h.customerID(w, r)
	if !ok {
		return
	}
	if !found {
		writeProductNotFound(w)
		return
	}
	body, status, err := h.read(r.Context(), productInventoryPath+"/"+url.PathEscape(id)+"?"+url.Values{productCustomerFilter: {customerID}}.Encode())
	if err != nil {
		writeProductUpstreamFailure(w, err)
		return
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		writeProductNotFound(w)
		return
	default:
		writeProductUpstreamFailure(w, errors.New("product inventory answered "+http.StatusText(status)))
		return
	}
	var p struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		writeProductUpstreamFailure(w, err)
		return
	}
	if p.Status == productStatusTerminated {
		writeJSON(w, http.StatusConflict, rpcFailureBody{Error: productAlreadyTerminatedMessage, CorrelationID: uuid.New().String()})
		return
	}

	reply, status, err := h.requestTermination(r.Context(), id)
	if err != nil {
		writeProductTerminationFailure(w, err)
		return
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		var o struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(reply, &o); err != nil || o.ID == "" {
			writeProductTerminationFailure(w, errors.New("order management answered an order without an id"))
			return
		}
		writeJSON(w, http.StatusOK, productTerminated{ID: id, OrderID: o.ID, State: "terminating"})
	case http.StatusNotFound:
		writeProductNotFound(w)
	case http.StatusConflict:
		cid := uuid.New().String()
		slog.Info("product termination refused by order management", "correlation_id", cid, "product_id", id, "reply", string(reply))
		writeJSON(w, http.StatusConflict, rpcFailureBody{Error: productNotTerminableMessage, CorrelationID: cid})
	case http.StatusNotImplemented:
		cid := uuid.New().String()
		slog.Error("order management cannot end products", "correlation_id", cid, "product_id", id, "reply", string(reply))
		writeJSON(w, http.StatusNotImplemented, rpcFailureBody{Error: productTerminationOffMessage, CorrelationID: cid})
	default:
		writeProductTerminationFailure(w, errors.New("order management answered "+http.StatusText(status)))
	}
}

// read GETs pathAndQuery from Product Inventory as the BFF and returns the body and status.
func (h *ProductHandler) read(ctx context.Context, pathAndQuery string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, productTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+pathAndQuery, nil)
	if err != nil {
		return nil, 0, err
	}
	if h.tokens != nil {
		token, err := h.tokens.Token(ctx)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return h.do(req)
}

// requestTermination POSTs the TMF622 ProductOrder_Create (one delete item) and returns the reply
// body (bounded) and status.
func (h *ProductHandler) requestTermination(ctx context.Context, id string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, productTimeout)
	defer cancel()
	// A map of strings always marshals.
	payload, _ := json.Marshal(map[string]any{
		"productOrderItem": []map[string]any{{"action": "delete", "product": map[string]string{"id": id}}},
		"note":             []map[string]string{{"text": customerTerminateNote}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.orderURL+productOrderPath, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.terminateTokens != nil {
		token, err := h.terminateTokens.Token(ctx)
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return h.do(req)
}

func (h *ProductHandler) do(req *http.Request) ([]byte, int, error) {
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProductBody))
	return body, resp.StatusCode, err
}

func writeProductTerminationFailure(w http.ResponseWriter, err error) {
	id := uuid.New().String()
	slog.Error("product termination failed", "correlation_id", id, "error", err)
	writeJSON(w, http.StatusBadGateway, rpcFailureBody{Error: "Failed to end the product. Reference: " + id, CorrelationID: id})
}
