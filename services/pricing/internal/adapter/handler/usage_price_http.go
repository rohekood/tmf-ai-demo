package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tmf/pkg/apiauth"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"
)

const (
	// UsagePricePath is the endpoint Rating asks what a quantity of usage costs. Its contract is
	// pinned by docs/interfaces/pricing-usage-price.json, which Rating's client test reads too.
	UsagePricePath = "/tmf-api/pricing/v1/usagePrice"

	// ScopeUsagePrice is the scope of the client-credentials token of a calling service (Rating);
	// no customer token carries it.
	ScopeUsagePrice = "usage:price"

	// maxUsagePriceBody bounds a question's body.
	maxUsagePriceBody = 4 << 10
)

// UsagePriceAPI serves POST UsagePricePath behind a bearer token of the scope usage:price.
type UsagePriceAPI struct {
	uc   ports.UsagePriceUseCase
	auth apiauth.Authenticator
}

// NewUsagePriceAPI returns the handler of the usage price endpoint. A nil auth (no AUTH_ISSUER_URL
// and AUTH_AUDIENCE configured) mounts the route as a 503: the endpoint is never open.
func NewUsagePriceAPI(uc ports.UsagePriceUseCase, auth apiauth.Authenticator) *UsagePriceAPI {
	return &UsagePriceAPI{uc: uc, auth: auth}
}

// Register mounts the route on mux.
func (a *UsagePriceAPI) Register(mux *http.ServeMux) {
	const pattern = "POST " + UsagePricePath
	if a.auth == nil {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "usage prices are not configured: Pricing has no token issuer (AUTH_ISSUER_URL, AUTH_AUDIENCE)")
		})
		return
	}
	mux.Handle(pattern, apiauth.Middleware(a.auth)(http.HandlerFunc(a.quote)))
}

// usagePriceRequest is the body Rating sends.
type usagePriceRequest struct {
	CustomerID string `json:"customerId"`
	OfferingID string `json:"offeringId"`
	UsageType  string `json:"usageType"`
	Quantity   int64  `json:"quantity"`
	UsageDate  string `json:"usageDate"`
}

// usagePriceAnswer is the 200 body: amounts are JSON numbers written from exact decimal text, so
// no float ever touches them (netAmount and taxAmount have two decimals, taxRate is the fraction).
type usagePriceAnswer struct {
	Currency  string      `json:"currency"`
	NetAmount json.Number `json:"netAmount"`
	TaxAmount json.Number `json:"taxAmount"`
	TaxRate   json.Number `json:"taxRate"`
}

func (a *UsagePriceAPI) quote(w http.ResponseWriter, r *http.Request) {
	// The scope is checked before the body is read.
	if p, _ := apiauth.PrincipalFrom(r.Context()); !p.HasScope(ScopeUsagePrice) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ScopeUsagePrice+`"`)
		writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+ScopeUsagePrice+" scope")
		return
	}
	query, err := decodeUsageQuery(http.MaxBytesReader(w, r.Body, maxUsagePriceBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
		return
	}
	quote, err := a.uc.QuoteUsage(r.Context(), query)
	switch {
	case errors.Is(err, domain.ErrInvalidUsageQuery):
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
	case errors.Is(err, domain.ErrNoUsagePrice):
		writeError(w, http.StatusNotFound, "notFound", "the offering has no usage price for the usage type")
	case errors.Is(err, domain.ErrCustomerNotReplicated):
		// Not a 404 (Rating reads that as "no price"): the customer event has not reached Pricing yet.
		w.Header().Set("Retry-After", "5")
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the customer is not known to Pricing yet, retry")
	case err != nil:
		slog.ErrorContext(r.Context(), "usage price failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "the usage price could not be computed")
	default:
		writeJSON(w, http.StatusOK, usagePriceAnswer{
			Currency: quote.Currency, NetAmount: json.Number(quote.NetAmount),
			TaxAmount: json.Number(quote.TaxAmount), TaxRate: json.Number(quote.TaxRate),
		})
	}
}

// decodeUsageQuery reads and checks the body: one JSON object, a whole-number quantity and an RFC
// 3339 usageDate; the rest of the validation is the domain's (domain.UsageQuery.Validate).
func decodeUsageQuery(body io.Reader) (domain.UsageQuery, error) {
	var req usagePriceRequest
	dec := json.NewDecoder(body)
	if err := dec.Decode(&req); err != nil {
		return domain.UsageQuery{}, errors.New("the body must be a JSON object {customerId, offeringId, usageType, quantity, usageDate}")
	}
	if dec.More() {
		return domain.UsageQuery{}, errors.New("the body must be one JSON object")
	}
	date, err := time.Parse(time.RFC3339, req.UsageDate)
	if err != nil {
		return domain.UsageQuery{}, errors.New("usageDate must be an RFC 3339 date-time")
	}
	return domain.UsageQuery{CustomerID: req.CustomerID, OfferingID: req.OfferingID, UsageType: req.UsageType, Quantity: req.Quantity, Date: date}, nil
}

type errorBody struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Code: code, Reason: http.StatusText(status), Message: message, Status: strconv.Itoa(status)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to write the response", "error", err)
	}
}
