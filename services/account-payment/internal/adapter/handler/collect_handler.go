package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

// BillCollectionPath is the collection of an issued bill: a service operation of this API, not a
// TMF676 resource (TMF676 has no "charge this bill with the method on file").
const BillCollectionPath = "/tmf-api/paymentManagement/v4/billCollection"

// ScopeCollectAny is the scope that lets a service charge the bill of any customer to the payment
// method on file (docs/architecture/API_AUTH.md). It moves money, so only Billing and Invoicing's
// own credential carries it: never a customer-facing credential.
const ScopeCollectAny = "payment:collect:any"

type billCollection struct {
	auth apiauth.Authenticator
}

// WithBillCollection adds POST .../billCollection, the collection of an issued bill with the payment
// method on file: every request needs a valid bearer token of auth (401) carrying ScopeCollectAny
// (403, checked before the body is read). Like the operator's refund it does not exist at all
// without this option, so money can never be taken through an unauthenticated route.
func WithBillCollection(auth apiauth.Authenticator) RestOption {
	return func(h *RestHandler) { h.collect = &billCollection{auth: auth} }
}

func (c *billCollection) handler(uc ports.UseCase) http.Handler {
	return apiauth.Middleware(c.auth)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := apiauth.PrincipalFrom(r.Context())
		if !p.HasScope(ScopeCollectAny) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ScopeCollectAny+`"`)
			writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+ScopeCollectAny+" scope")
			return
		}
		c.collect(w, r, uc, p.Subject)
	}))
}

// collect charges the bill. The body is {"customerId", "bill": {"id"}, "billIssuedAt", "amount": {"unit","value"}}.
// Nothing is charged without the customer's consent to recurring charges that predates billIssuedAt
// (409 noConsent, consentWithdrawn or consentAfterBill).
// A bill collected for the first time answers 201 with the payment (declined or not: a decline is a
// result), a repeat answers 200 with the stored payment and Idempotent-Replayed: true. The gateway
// is asked once per bill however often, and from however many replicas, this is called.
func (c *billCollection) collect(w http.ResponseWriter, r *http.Request, uc ports.UseCase, actor string) {
	var body struct {
		CustomerID string   `json:"customerId"`
		Bill       *refBody `json:"bill"`
		// BillIssuedAt is when the bill was issued: the customer's consent must predate it.
		BillIssuedAt *time.Time `json:"billIssuedAt"`
		Amount       *struct {
			Unit  string      `json:"unit"`
			Value json.Number `json:"value"`
		} `json:"amount"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.CustomerID == "" || body.Bill == nil || body.Amount == nil || body.BillIssuedAt == nil {
		writeError(w, http.StatusBadRequest, "badRequest", "customerId, bill {id}, billIssuedAt and amount {unit, value} are required")
		return
	}
	minor, err := domain.ParseAmount(body.Amount.Value.String())
	if err != nil {
		writeFailure(w, err)
		return
	}
	ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, actor)
	p, replayed, err := uc.CollectBill(ctx, domain.CollectRequest{
		CustomerID: body.CustomerID, BillID: body.Bill.ID, Currency: body.Amount.Unit, AmountMinor: minor,
		BillIssuedAt: body.BillIssuedAt.UTC(),
	})
	if err != nil {
		if errors.Is(err, domain.ErrNoPaymentMethod) {
			slog.WarnContext(ctx, "a bill cannot be collected: the billing account has no payment method on file", "billId", body.Bill.ID)
		}
		writeFailure(w, err)
		return
	}
	if replayed {
		w.Header().Set(ReplayedHeader, "true")
		writeJSON(w, http.StatusOK, paymentOf(p))
		return
	}
	w.Header().Set("Location", PaymentPath+"/"+p.ID)
	writeJSON(w, http.StatusCreated, paymentOf(p))
}
