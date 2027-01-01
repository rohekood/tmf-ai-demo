// Package handler is the HTTP adapter: the TMF666 billing account and TMF676 payment APIs.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

const (
	// AccountPath is the TMF666 BillingAccount collection.
	AccountPath = "/tmf-api/accountManagement/v4/billingAccount"
	// PaymentPath is the TMF676 Payment collection.
	PaymentPath = "/tmf-api/paymentManagement/v4/payment"

	// CustomerFilter is the TMF query parameter that lists one customer's billing accounts.
	CustomerFilter = "relatedParty.id"
	// AccountFilter lists one billing account's payments.
	AccountFilter = "account.id"

	// IdempotencyKeyHeader carries the client's key of a payment capture.
	IdempotencyKeyHeader = "Idempotency-Key"
	// ReplayedHeader is "true" on the response of a capture that repeated an earlier one.
	ReplayedHeader = "Idempotent-Replayed"

	roleCustomer = "customer"

	defaultLimit = 100
	maxLimit     = 500

	// maxBody bounds a request body: both resources are a few fields.
	maxBody = 1 << 16
)

// RestHandler serves the billing account (create, read) and payment (capture, read) resources and,
// when WithOperatorRefund is given, the operator's refund of a bill payment.
type RestHandler struct {
	uc      ports.UseCase
	refund  *operatorRefund
	collect *billCollection
	consent *recurringConsent
}

// RestOption configures NewRestHandler.
type RestOption func(*RestHandler)

// NewRestHandler returns a RestHandler over uc.
func NewRestHandler(uc ports.UseCase, opts ...RestOption) *RestHandler {
	h := &RestHandler{uc: uc}
	for _, o := range opts {
		o(h)
	}
	return h
}

// Handler returns the routes and a JSON 404 for everything else.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+AccountPath, h.createAccount)
	mux.HandleFunc("GET "+AccountPath, h.listAccounts)
	mux.HandleFunc("GET "+AccountPath+"/{id}", h.getAccount)
	mux.HandleFunc("POST "+PaymentPath, h.capturePayment)
	mux.HandleFunc("GET "+PaymentPath, h.listPayments)
	mux.HandleFunc("GET "+PaymentPath+"/{id}", h.getPayment)
	if h.refund != nil {
		// The one route behind a token: without WithOperatorRefund it does not exist at all, so
		// the refund can never be reached unauthenticated.
		mux.Handle("POST "+PaymentPath+"/{id}/refund", h.refund.handler(h.uc))
	}
	if h.collect != nil {
		// Behind a token like the refund: without WithBillCollection the route does not exist.
		mux.Handle("POST "+BillCollectionPath, h.collect.handler(h.uc))
	}
	if h.consent != nil {
		h.consent.routes(mux, h.uc)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return mux
}

type relatedParty struct {
	ID           string `json:"id"`
	Role         string `json:"role"`
	ReferredType string `json:"@referredType,omitempty"`
}

type billingAccount struct {
	ID           string         `json:"id"`
	Href         string         `json:"href"`
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	State        string         `json:"state"`
	RelatedParty []relatedParty `json:"relatedParty"`
	LastModified time.Time      `json:"lastModified"`
	Type         string         `json:"@type"`
}

func accountOf(a domain.Account) billingAccount {
	return billingAccount{
		ID: a.ID, Href: AccountPath + "/" + a.ID, Name: a.Name, Description: a.Description, State: a.State,
		RelatedParty: []relatedParty{{ID: a.CustomerID, Role: roleCustomer, ReferredType: "Customer"}},
		LastModified: a.UpdatedAt, Type: "BillingAccount",
	}
}

// money is a TMF Money: the value is the decimal amount in the unit's major unit.
type money struct {
	Unit  string      `json:"unit"`
	Value json.Number `json:"value"`
}

// decimalOf renders minor units (cents) as an exact decimal with two fraction digits, e.g.
// 1 -> 0.01 and -250 -> -2.50, with integer arithmetic only.
func decimalOf(minor int64) json.Number {
	sign := ""
	// Work on the unsigned magnitude so math.MinInt64 does not overflow.
	mag := uint64(minor)
	if minor < 0 {
		sign = "-"
		mag = -mag
	}
	return json.Number(fmt.Sprintf("%s%d.%02d", sign, mag/100, mag%100))
}

type ref struct {
	ID           string `json:"id"`
	Href         string `json:"href,omitempty"`
	ReferredType string `json:"@referredType,omitempty"`
}

// refBody is a TMF reference as a client may send it; only the id is used.
type refBody struct {
	ID           string `json:"id"`
	Href         string `json:"href"`
	ReferredType string `json:"@referredType"`
}

type payment struct {
	ID            string    `json:"id"`
	Href          string    `json:"href"`
	CorrelatorID  string    `json:"correlatorId"`
	Name          string    `json:"name,omitempty"`
	Description   string    `json:"description,omitempty"`
	Status        string    `json:"status"`
	StatusReason  string    `json:"statusReason,omitempty"`
	PaymentDate   time.Time `json:"paymentDate"`
	Amount        money     `json:"amount"`
	TotalAmount   money     `json:"totalAmount"`
	Account       ref       `json:"account"`
	PaymentMethod ref       `json:"paymentMethod"`
	AuthCode      string    `json:"authorizationCode"`
	// PaymentItem names the customer bill the payment pays; absent when it names none.
	PaymentItem []paymentItem `json:"paymentItem,omitempty"`
	Type        string        `json:"@type"`
}

// paymentItem is the TMF676 PaymentItem of a payment: the customer bill it pays. The whole payment
// pays that bill (no per-item amount): Billing and Invoicing allocates it.
type paymentItem struct {
	Item ref `json:"item"`
}

// BillPath is Billing and Invoicing's TMF678 customerBill collection, the href of a payment item.
const BillPath = "/tmf-api/customerBillManagement/v4/customerBill"

// billReferredType is the @referredType of a payment item that is a customer bill.
const billReferredType = "CustomerBill"

func paymentOf(p domain.Payment) payment {
	amount := money{Unit: p.Currency, Value: decimalOf(p.AmountMinor)}
	var items []paymentItem
	if p.BillID != "" {
		items = []paymentItem{{Item: ref{ID: p.BillID, Href: BillPath + "/" + p.BillID, ReferredType: billReferredType}}}
	}
	return payment{PaymentItem: items,
		ID: p.ID, Href: PaymentPath + "/" + p.ID, CorrelatorID: p.IdempotencyKey, Name: p.Name,
		Description: p.Description, Status: p.Status, StatusReason: p.DeclineReason, PaymentDate: p.PaymentDate,
		Amount: amount, TotalAmount: amount,
		Account:       ref{ID: p.AccountID, Href: AccountPath + "/" + p.AccountID, ReferredType: "BillingAccount"},
		PaymentMethod: ref{ID: p.PaymentMethodID, ReferredType: "PaymentMethod"},
		AuthCode:      p.GatewayReference, Type: "Payment",
	}
}

// decode reads the body into v, refusing unknown fields (a misspelt field must not be silently
// ignored: for a payment it would change what the idempotency key stands for).
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body is not a valid JSON object of this resource: "+err.Error())
		return false
	}
	return true
}

func (h *RestHandler) createAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name         string `json:"name"`
		Description  string `json:"description"`
		RelatedParty []struct {
			refBody
			Role string `json:"role"`
		} `json:"relatedParty"`
		Type string `json:"@type"`
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.RelatedParty) != 1 || !strings.EqualFold(body.RelatedParty[0].Role, roleCustomer) {
		writeError(w, http.StatusBadRequest, "badRequest", `relatedParty must hold exactly one party with role "customer"`)
		return
	}
	a, err := h.uc.CreateAccount(r.Context(), body.RelatedParty[0].ID, body.Name, body.Description)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", AccountPath+"/"+a.ID)
	writeJSON(w, http.StatusCreated, accountOf(a))
}

func (h *RestHandler) getAccount(w http.ResponseWriter, r *http.Request) {
	a, err := h.uc.GetAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, accountOf(a))
}

func (h *RestHandler) listAccounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	accounts, err := h.uc.ListAccounts(r.Context(), q.Get(CustomerFilter), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]billingAccount, len(accounts))
	for i, a := range accounts {
		out[i] = accountOf(a)
	}
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

// capturePayment captures a payment. The Idempotency-Key header is required: the same key with the
// same body returns the first result (200, Idempotent-Replayed: true), the same key with another
// body is 422, a new key creates the payment (201), declined or not.
func (h *RestHandler) capturePayment(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Amount      *struct {
			Unit  string      `json:"unit"`
			Value json.Number `json:"value"`
		} `json:"amount"`
		Account       *refBody          `json:"account"`
		PaymentMethod *refBody          `json:"paymentMethod"`
		PaymentItem   []paymentItemBody `json:"paymentItem"`
		Type          string            `json:"@type"`
	}
	if !decode(w, r, &body) {
		return
	}
	billID, ok := billOf(w, body.PaymentItem)
	if !ok {
		return
	}
	if body.Amount == nil || body.Account == nil || body.PaymentMethod == nil {
		writeError(w, http.StatusBadRequest, "badRequest", "amount {unit, value}, account {id} and paymentMethod {id} are required")
		return
	}
	minor, err := domain.ParseAmount(body.Amount.Value.String())
	if err != nil {
		writeFailure(w, err)
		return
	}
	p, replayed, err := h.uc.CapturePayment(r.Context(), domain.CaptureRequest{
		AccountID: body.Account.ID, IdempotencyKey: r.Header.Get(IdempotencyKeyHeader),
		Name: body.Name, Description: body.Description, PaymentMethodID: body.PaymentMethod.ID,
		Currency: body.Amount.Unit, AmountMinor: minor, BillID: billID,
	})
	if err != nil {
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

// paymentItemBody is a payment item as a client may send it.
type paymentItemBody struct {
	Item *refBody `json:"item"`
}

// billOf reads the customer bill a capture names: at most one payment item, whose item is a
// CustomerBill reference. A payment pays one bill whole, so more than one item, an item without a
// reference, or one of another type is a 400 (written here).
func billOf(w http.ResponseWriter, items []paymentItemBody) (string, bool) {
	if len(items) == 0 {
		return "", true
	}
	if len(items) > 1 || items[0].Item == nil || items[0].Item.ID == "" ||
		(items[0].Item.ReferredType != "" && items[0].Item.ReferredType != billReferredType) {
		writeError(w, http.StatusBadRequest, "badRequest", `paymentItem must be one item {"item":{"id":"<customerBillId>","@referredType":"CustomerBill"}}`)
		return "", false
	}
	return items[0].Item.ID, true
}

func (h *RestHandler) getPayment(w http.ResponseWriter, r *http.Request) {
	p, err := h.uc.GetPayment(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, paymentOf(p))
}

func (h *RestHandler) listPayments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	payments, err := h.uc.ListPayments(r.Context(), q.Get(AccountFilter), offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]payment, len(payments))
	for i, p := range payments {
		out[i] = paymentOf(p)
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
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	case errors.Is(err, domain.ErrInvalid):
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
	case errors.Is(err, domain.ErrAccountExists):
		writeError(w, http.StatusConflict, "accountExists", err.Error())
	case errors.Is(err, domain.ErrCustomerErased):
		writeError(w, http.StatusConflict, "customerErased", err.Error())
	case errors.Is(err, domain.ErrUnknownAccount):
		writeError(w, http.StatusUnprocessableEntity, "unknownAccount", err.Error())
	case errors.Is(err, domain.ErrUnknownPaymentMethod):
		writeError(w, http.StatusUnprocessableEntity, "unknownPaymentMethod", err.Error())
	case errors.Is(err, domain.ErrConsentChanged):
		writeError(w, http.StatusConflict, "consentChanged", err.Error())
	case errors.Is(err, domain.ErrAccountNotActive):
		writeError(w, http.StatusUnprocessableEntity, "accountNotActive", err.Error())
	case errors.Is(err, domain.ErrKeyReused):
		writeError(w, http.StatusUnprocessableEntity, "idempotencyKeyReused", err.Error())
	case errors.Is(err, domain.ErrNoPaymentMethod):
		writeError(w, http.StatusConflict, "noPaymentMethod", err.Error())
	case errors.Is(err, domain.ErrNoConsent):
		writeError(w, http.StatusConflict, "noConsent", err.Error())
	case errors.Is(err, domain.ErrConsentWithdrawn):
		writeError(w, http.StatusConflict, "consentWithdrawn", err.Error())
	case errors.Is(err, domain.ErrConsentAfterBill):
		writeError(w, http.StatusConflict, "consentAfterBill", err.Error())
	case errors.Is(err, domain.ErrNotBillPayment):
		writeError(w, http.StatusUnprocessableEntity, "notBillPayment", err.Error())
	case errors.Is(err, domain.ErrNotRefundable):
		writeError(w, http.StatusConflict, "notRefundable", err.Error())
	case errors.Is(err, domain.ErrRefundDeclined):
		writeError(w, http.StatusUnprocessableEntity, "refundDeclined", err.Error())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		// e.g. a capture that waited too long behind another one with the same key: retry-able.
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the request timed out or was cancelled; retry with the same idempotency key")
	default:
		slog.Error("account-payment request failed", "error", err)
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
