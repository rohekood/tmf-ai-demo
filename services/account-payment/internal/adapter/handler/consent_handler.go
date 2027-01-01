package handler

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

// ConsentPath is the collection of the customer's agreements to recurring charges. It is an extension
// resource of the TMF676 payment API: TMF670 (Payment Method Management) holds the authorisation and
// status of a payment method and TMF676 only refers to it, and neither has a resource for the
// customer's evidence of a mandate, so the service models it as a sub-resource of a payment method
// with the TMF fields (account, paymentMethod, relatedParty, validFor, status).
const ConsentPath = "/tmf-api/paymentManagement/v4/recurringPaymentConsent"

// The scopes of the consent routes (docs/architecture/API_AUTH.md). The plain scopes reach only the
// token's own customer's consents (the customer claim); the :any scopes belong to a calling service
// (the BFF, after its own check of who is asking) or an operator.
const (
	ScopeConsentRead     = "paymentconsent:read"
	ScopeConsentReadAny  = "paymentconsent:read:any"
	ScopeConsentWrite    = "paymentconsent:write"
	ScopeConsentWriteAny = "paymentconsent:write:any"
)

// consentReferredType is the @referredType of the order a consent was given on.
const consentReferredType = "ProductOrder"

type recurringConsent struct {
	auth apiauth.Authenticator
}

// WithRecurringConsent adds the routes of the customer's consent to recurring charges: record (POST),
// read (GET, list) and withdraw (POST .../{id}/withdraw). Every request needs a valid bearer token of
// auth (401) and the scope of the route (403 before the body or id is read); the token subject is the
// audit user of the change. Like the refund and the collection, the routes do not exist without it.
func WithRecurringConsent(auth apiauth.Authenticator) RestOption {
	return func(h *RestHandler) { h.consent = &recurringConsent{auth: auth} }
}

func (c *recurringConsent) routes(mux *http.ServeMux, uc ports.UseCase) {
	guard := apiauth.Middleware(c.auth)
	mux.Handle("POST "+ConsentPath, guard(c.scoped(ScopeConsentWrite, ScopeConsentWriteAny, uc, c.record)))
	mux.Handle("GET "+ConsentPath, guard(c.scoped(ScopeConsentRead, ScopeConsentReadAny, uc, c.list)))
	mux.Handle("GET "+ConsentPath+"/{id}", guard(c.scoped(ScopeConsentRead, ScopeConsentReadAny, uc, c.get)))
	mux.Handle("POST "+ConsentPath+"/{id}/withdraw", guard(c.scoped(ScopeConsentWrite, ScopeConsentWriteAny, uc, c.withdraw)))
}

// reach is whose consents a caller may touch: all of them (any) or the records of one customer.
type reach struct {
	any   bool
	owner string
	actor string
}

func (r reach) allows(customerID string) bool { return r.any || r.owner == customerID }

type reachHandler func(w http.ResponseWriter, r *http.Request, uc ports.UseCase, who reach)

// scoped checks the scope before anything of the request is read: the :any scope reaches every
// customer, the plain one needs the customer claim and reaches that customer only.
func (c *recurringConsent) scoped(plain, anyScope string, uc ports.UseCase, next reachHandler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := apiauth.PrincipalFrom(r.Context())
		who := reach{actor: p.Subject}
		switch {
		case p.HasScope(anyScope):
			who.any = true
		case p.HasScope(plain) && p.CustomerID != "":
			who.owner = p.CustomerID
		default:
			w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+plain+`"`)
			writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+plain+" scope with a customer claim, or "+anyScope)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, p.Subject)), uc, who)
	})
}

type consentBody struct {
	ID            string         `json:"id"`
	Href          string         `json:"href"`
	Status        string         `json:"status"`
	Account       ref            `json:"account"`
	PaymentMethod ref            `json:"paymentMethod"`
	ConsentText   ref            `json:"consentText"`
	Channel       string         `json:"channel"`
	Order         *ref           `json:"order,omitempty"`
	RelatedParty  []relatedParty `json:"relatedParty"`
	ValidFor      validFor       `json:"validFor"`
	Type          string         `json:"@type"`
}

type validFor struct {
	Start time.Time  `json:"startDateTime"`
	End   *time.Time `json:"endDateTime,omitempty"`
}

func consentOf(c domain.Consent) consentBody {
	b := consentBody{
		ID: c.ID, Href: ConsentPath + "/" + c.ID, Status: "active", Channel: c.Channel,
		Account:       ref{ID: c.AccountID, Href: AccountPath + "/" + c.AccountID, ReferredType: "BillingAccount"},
		PaymentMethod: ref{ID: c.PaymentMethodRef, ReferredType: "PaymentMethod"},
		ConsentText:   ref{ID: c.TextVersion, ReferredType: "ConsentText"},
		RelatedParty:  []relatedParty{{ID: c.CustomerID, Role: roleCustomer, ReferredType: "Customer"}},
		ValidFor:      validFor{Start: c.GivenAt}, Type: "RecurringPaymentConsent",
	}
	if c.OrderID != "" {
		b.Order = &ref{ID: c.OrderID, ReferredType: consentReferredType}
	}
	if !c.Active() {
		end := c.WithdrawnAt
		b.Status, b.ValidFor.End = "withdrawn", &end
	}
	return b
}

// record stores the agreement. The body is {relatedParty: [{id, role: customer}], paymentMethod: {id},
// consentText: {id}, channel, order: {id}}; the time is the service's. 201 with the consent, or 200
// with Idempotent-Replayed: true for a repeat of an agreement that still stands.
func (c *recurringConsent) record(w http.ResponseWriter, r *http.Request, uc ports.UseCase, who reach) {
	var body struct {
		RelatedParty []struct {
			refBody
			Role string `json:"role"`
		} `json:"relatedParty"`
		PaymentMethod *refBody `json:"paymentMethod"`
		ConsentText   *refBody `json:"consentText"`
		Channel       string   `json:"channel"`
		Order         *refBody `json:"order"`
		Type          string   `json:"@type"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.RelatedParty) != 1 || body.RelatedParty[0].Role != roleCustomer || body.PaymentMethod == nil || body.ConsentText == nil {
		writeError(w, http.StatusBadRequest, "badRequest", `relatedParty (one party with role "customer"), paymentMethod {id} and consentText {id} are required`)
		return
	}
	customer := body.RelatedParty[0].ID
	if !who.allows(customer) {
		writeError(w, http.StatusForbidden, "forbidden", "a customer records a consent for their own account only")
		return
	}
	req := domain.ConsentRequest{CustomerID: customer, PaymentMethodRef: body.PaymentMethod.ID, TextVersion: body.ConsentText.ID, Channel: body.Channel}
	if body.Order != nil {
		req.OrderID = body.Order.ID
	}
	consent, created, err := uc.RecordConsent(r.Context(), req)
	if err != nil {
		writeFailure(w, err)
		return
	}
	slog.InfoContext(r.Context(), "consent to recurring charges recorded", "consentId", consent.ID, "billingAccountId", consent.AccountID,
		"textVersion", consent.TextVersion, "channel", consent.Channel, "actor", who.actor, "repeat", !created)
	if !created {
		w.Header().Set(ReplayedHeader, "true")
		writeJSON(w, http.StatusOK, consentOf(consent))
		return
	}
	w.Header().Set("Location", ConsentPath+"/"+consent.ID)
	writeJSON(w, http.StatusCreated, consentOf(consent))
}

// find reads a consent the caller may see: another customer's is a 404 like an unknown id.
func (c *recurringConsent) find(w http.ResponseWriter, r *http.Request, uc ports.UseCase, who reach) (domain.Consent, bool) {
	consent, err := uc.GetConsent(r.Context(), r.PathValue("id"))
	if err == nil && !who.allows(consent.CustomerID) {
		err = domain.ErrNotFound
	}
	if err != nil {
		writeFailure(w, err)
		return domain.Consent{}, false
	}
	return consent, true
}

func (c *recurringConsent) get(w http.ResponseWriter, r *http.Request, uc ports.UseCase, who reach) {
	if consent, ok := c.find(w, r, uc, who); ok {
		writeJSON(w, http.StatusOK, consentOf(consent))
	}
}

// withdraw ends the agreement: bills charged from now on need a new one. 200 with the consent; a
// repeat answers the stored withdrawal with Idempotent-Replayed: true.
func (c *recurringConsent) withdraw(w http.ResponseWriter, r *http.Request, uc ports.UseCase, who reach) {
	if _, ok := c.find(w, r, uc, who); !ok {
		return
	}
	consent, changed, err := uc.WithdrawConsent(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	slog.WarnContext(r.Context(), "consent to recurring charges withdrawn", "consentId", consent.ID, "billingAccountId", consent.AccountID,
		"actor", who.actor, "repeat", !changed)
	if !changed {
		w.Header().Set(ReplayedHeader, "true")
	}
	writeJSON(w, http.StatusOK, consentOf(consent))
}

// list reads consents, newest first, filtered on relatedParty.id. A customer scope may leave the filter
// out (it reads its own) and is refused (403) another customer's; an empty filter value is a 400.
func (c *recurringConsent) list(w http.ResponseWriter, r *http.Request, uc ports.UseCase, who reach) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	customer := q.Get(CustomerFilter)
	if q.Has(CustomerFilter) && customer == "" {
		writeError(w, http.StatusBadRequest, "badRequest", CustomerFilter+" must not be empty")
		return
	}
	if !who.any {
		if customer == "" {
			customer = who.owner
		}
		if !who.allows(customer) {
			writeError(w, http.StatusForbidden, "forbidden", "a customer reads their own consents only")
			return
		}
	}
	consents, err := uc.ListConsents(r.Context(), customer, offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]consentBody, len(consents))
	for i, consent := range consents {
		out[i] = consentOf(consent)
	}
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}
