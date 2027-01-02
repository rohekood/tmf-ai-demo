package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tmf/services/quote/internal/core/domain"
	"tmf/services/quote/internal/core/ports"
)

const (
	// BasePath is the TMF648 Quote collection.
	BasePath = "/tmf-api/quoteManagement/v4/quote"

	// CustomerFilter is the TMF query parameter that lists one customer's quotes.
	CustomerFilter = "relatedParty.id"

	defaultLimit = 100
	maxLimit     = 500

	// maxBody bounds a request body: a quote request is a cart id.
	maxBody = 1 << 16
)

// RestHandler serves the TMF648 Quote resource: create from a priced cart, read, and accept, reject or cancel.
type RestHandler struct{ uc ports.QuoteUseCase }

// NewRestHandler returns a RestHandler over uc.
func NewRestHandler(uc ports.QuoteUseCase) *RestHandler { return &RestHandler{uc: uc} }

// Handler returns the routes: the collection, one quote, and a JSON 404 for everything else.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+BasePath, h.create)
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("PATCH "+BasePath+"/{id}", h.patch)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return mux
}

// priceTypeOneTime is the TMF648 priceType of the one-time fee price: charged once, with the first bill.
const priceTypeOneTime = "oneTime"

type money struct {
	Unit  string  `json:"unit"`
	Value float64 `json:"value"`
}

type price struct {
	DutyFreeAmount    money    `json:"dutyFreeAmount"`
	TaxIncludedAmount *money   `json:"taxIncludedAmount,omitempty"`
	TaxRate           *float64 `json:"taxRate,omitempty"`
}

type itemPrice struct {
	PriceType string `json:"priceType"`
	Price     price  `json:"price"`
	// PriceAlteration (TMF648 QuotePrice) is on the unitPrice entry of a discounted item.
	PriceAlteration []priceAlteration `json:"priceAlteration,omitempty"`
}

// priceAlteration is the TMF648 PriceAlteration: the price is negative, net like unitPrice.
type priceAlteration struct {
	Name      string `json:"name"`
	PriceType string `json:"priceType"`
	Price     price  `json:"price"`
}

type ref struct {
	ID string `json:"id"`
}

type quoteItem struct {
	ID              string      `json:"id"`
	Action          string      `json:"action"`
	Quantity        int         `json:"quantity"`
	ProductOffering ref         `json:"productOffering"`
	QuoteItemPrice  []itemPrice `json:"quoteItemPrice"`
}

type relatedParty struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

type validFor struct {
	StartDateTime time.Time `json:"startDateTime"`
	EndDateTime   time.Time `json:"endDateTime"`
}

// quote is the TMF648 representation of a quote. CartID is a vendor extension: the cart the
// quote was created from; CartVersion is the cart version its prices are for, so a client can
// compare it with the cart's current version.
type quote struct {
	ID                  string         `json:"id"`
	Href                string         `json:"href"`
	State               string         `json:"state"`
	QuoteDate           time.Time      `json:"quoteDate"`
	ValidFor            validFor       `json:"validFor"`
	EffectiveCompletion *time.Time     `json:"effectiveQuoteCompletionDate,omitempty"`
	CartID              string         `json:"cartId"`
	CartVersion         int            `json:"cartVersion"`
	Party               []relatedParty `json:"relatedParty,omitempty"`
	QuoteItem           []quoteItem    `json:"quoteItem"`
	QuoteTotalPrice     []itemPrice    `json:"quoteTotalPrice"`
	Type                string         `json:"@type"`
}

func fromDomain(q domain.Quote, now time.Time) quote {
	items := make([]quoteItem, len(q.Items))
	for i, it := range q.Items {
		items[i] = quoteItem{
			ID: it.ID, Action: "add", Quantity: it.Quantity, ProductOffering: ref{ID: it.OfferingID},
			QuoteItemPrice: []itemPrice{{PriceType: "unitPrice", Price: price{DutyFreeAmount: money{Unit: it.Currency, Value: it.UnitAmount}, TaxRate: it.TaxRate}}},
		}
		for _, a := range it.PriceAlterations {
			items[i].QuoteItemPrice[0].PriceAlteration = append(items[i].QuoteItemPrice[0].PriceAlteration, priceAlteration{
				Name: a.Name, PriceType: a.PriceType,
				Price: price{DutyFreeAmount: money{Unit: a.Price.DutyFreeAmount.Unit, Value: a.Price.DutyFreeAmount.Value}}})
		}
		if fee := it.OneTime; fee != nil {
			// The fee of one unit, net, with its VAT rate: the line's net and VAT are in the totals.
			rate := fee.TaxRate
			items[i].QuoteItemPrice = append(items[i].QuoteItemPrice, itemPrice{PriceType: priceTypeOneTime,
				Price: price{DutyFreeAmount: money{Unit: it.Currency, Value: fee.UnitAmount}, TaxRate: &rate}})
		}
	}
	gross, rate := money{Unit: q.Totals.Currency, Value: q.Totals.Gross}, q.Totals.TaxRate
	out := quote{
		ID: q.ID, Href: BasePath + "/" + q.ID, State: q.EffectiveState(now), QuoteDate: q.CreatedAt,
		ValidFor:            validFor{StartDateTime: q.CreatedAt, EndDateTime: q.ValidUntil},
		EffectiveCompletion: q.AcceptedAt, CartID: q.CartID, CartVersion: q.CartVersion, QuoteItem: items,
		QuoteTotalPrice: []itemPrice{{PriceType: "total", Price: price{
			DutyFreeAmount: money{Unit: q.Totals.Currency, Value: q.Totals.Net}, TaxIncludedAmount: &gross, TaxRate: &rate,
		}}},
		Type: "Quote",
	}
	if fee := q.Totals.OneTime; fee != nil {
		feeGross, feeRate := money{Unit: q.Totals.Currency, Value: fee.Gross}, fee.TaxRate
		out.QuoteTotalPrice = append(out.QuoteTotalPrice, itemPrice{PriceType: priceTypeOneTime, Price: price{
			DutyFreeAmount: money{Unit: q.Totals.Currency, Value: fee.Net}, TaxIncludedAmount: &feeGross, TaxRate: &feeRate,
		}})
	}
	if q.CustomerID != "" {
		out.Party = []relatedParty{{ID: q.CustomerID, Role: "customer"}}
	}
	return out
}

func (h *RestHandler) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CartID string `json:"cartId"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body must be a JSON object with a cartId")
		return
	}
	q, err := h.uc.CreateQuote(r.Context(), body.CartID)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", BasePath+"/"+q.ID)
	writeJSON(w, http.StatusCreated, fromDomain(q, h.uc.Now()))
}

func (h *RestHandler) get(w http.ResponseWriter, r *http.Request) {
	q, err := h.uc.GetQuote(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(q, h.uc.Now()))
}

// patch is the state transition: {"state":"accepted"}, {"state":"rejected"} or
// {"state":"cancelled"} (the customer's answer to an approved quote); any other state is refused.
func (h *RestHandler) patch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		State string `json:"state"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	transitions := map[string]func(context.Context, string) (domain.Quote, error){
		domain.StateAccepted:  h.uc.AcceptQuote,
		domain.StateRejected:  h.uc.RejectQuote,
		domain.StateCancelled: h.uc.CancelQuote,
	}
	var transition func(context.Context, string) (domain.Quote, error)
	err := json.NewDecoder(r.Body).Decode(&body)
	if err == nil {
		transition = transitions[body.State]
	}
	if transition == nil {
		writeError(w, http.StatusBadRequest, "badRequest", `the body must be {"state":"accepted"}, {"state":"rejected"} or {"state":"cancelled"}`)
		return
	}
	q, err := transition(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(q, h.uc.Now()))
}

func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	quotes, err := h.uc.ListQuotes(r.Context(), q.Get(CustomerFilter), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	now := h.uc.Now()
	out := make([]quote, len(quotes))
	for i, dq := range quotes {
		out[i] = fromDomain(dq, now)
	}
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

// paging parses offset (default 0) and limit (default defaultLimit); ok is false for a value that
// is not an integer in range.
func paging(offsetStr, limitStr string) (offset, limit int, ok bool) {
	offset, limit = 0, defaultLimit
	if offsetStr != "" {
		n, err := strconv.Atoi(offsetStr)
		if err != nil || n < 0 {
			return 0, 0, false
		}
		offset = n
	}
	if limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 || n > maxLimit {
			return 0, 0, false
		}
		limit = n
	}
	return offset, limit, true
}

func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "quote not found")
	case errors.Is(err, domain.ErrInvalidRequest):
		writeError(w, http.StatusBadRequest, "badRequest", "cartId is required")
	case errors.Is(err, domain.ErrCartNotPriced):
		writeError(w, http.StatusConflict, "cartNotPriced", "the cart has not been priced by Pricing, or has no items")
	case errors.Is(err, domain.ErrCartPricingPending):
		writeError(w, http.StatusConflict, "cartPricingPending", "the cart changed and Pricing has not priced the new version yet; retry shortly")
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, http.StatusConflict, "invalidTransition", "the quote's state does not allow this transition")
	case errors.Is(err, domain.ErrQuoteExpired):
		writeError(w, http.StatusConflict, "quoteExpired", "the quote is past its validity and can no longer be accepted")
	default:
		slog.Error("quote request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

func writeError(w http.ResponseWriter, status int, code, reason string) {
	writeJSON(w, status, map[string]string{"code": code, "reason": reason})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("failed to encode response", "error", err)
	}
}
