package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tmf/pkg/apiauth"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

const (
	// ExemptionsPath is the collection of credit exemptions of the admin API.
	ExemptionsPath = "/credit-check-api/v1/exemptions"

	// maxBodyBytes bounds a request body: a grant is a few hundred bytes.
	maxBodyBytes = 16 << 10
)

// ScopeExemptionAdmin is the scope of the admin API (docs/architecture/API_AUTH.md): it lets an
// operator list, grant and revoke the credit exemptions of any customer. There is no customer-level
// variant: a customer never reads or changes an exemption.
const ScopeExemptionAdmin = "credit-exemption:manage:any"

// ExemptionHandler serves the admin API of the credit exemptions. Every request needs a valid
// bearer token (apiauth.Middleware, a 401 otherwise, also for an unknown path) carrying
// ScopeExemptionAdmin (403 otherwise).
type ExemptionHandler struct {
	uc   ports.ExemptionAdminUseCase
	auth apiauth.Authenticator
	log  *slog.Logger
}

// NewExemptionHandler returns the handler over uc, accepting the tokens auth accepts.
func NewExemptionHandler(uc ports.ExemptionAdminUseCase, auth apiauth.Authenticator, logger *slog.Logger) *ExemptionHandler {
	return &ExemptionHandler{uc: uc, auth: auth, log: logger}
}

// Handler returns the routes: list, grant and revoke, and a JSON 404 for everything else, all
// behind the token and scope check.
func (h *ExemptionHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ExemptionsPath, h.admin(h.list))
	mux.HandleFunc("POST "+ExemptionsPath, h.admin(h.grant))
	mux.HandleFunc("POST "+ExemptionsPath+"/{id}/revoke", h.admin(h.revoke))
	mux.HandleFunc("/", h.admin(func(w http.ResponseWriter, _ *http.Request, _ string) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	}))
	return apiauth.Middleware(h.auth)(mux)
}

// admin checks the scope and hands the caller's subject (the acting operator) on.
func (h *ExemptionHandler) admin(next func(w http.ResponseWriter, r *http.Request, actor string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, _ := apiauth.PrincipalFrom(r.Context())
		if !p.HasScope(ScopeExemptionAdmin) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ScopeExemptionAdmin+`"`)
			writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+ScopeExemptionAdmin+" scope")
			return
		}
		next(w, r, p.Subject)
	}
}

// exemptionBody is an exemption as the API shows it.
type exemptionBody struct {
	ID         string     `json:"id"`
	CustomerID string     `json:"customerId"`
	Currency   string     `json:"currency"`
	Reason     string     `json:"reason"`
	GrantedBy  string     `json:"grantedBy"`
	ValidFrom  time.Time  `json:"validFrom"`
	ValidUntil *time.Time `json:"validUntil,omitempty"`
	Status     string     `json:"status"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	RevokedBy  string     `json:"revokedBy,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
}

func (h *ExemptionHandler) body(e domain.Exemption) exemptionBody {
	return exemptionBody{
		ID: e.ID, CustomerID: e.CustomerID, Currency: e.Currency, Reason: e.Reason, GrantedBy: e.GrantedBy,
		ValidFrom: e.ValidFrom, ValidUntil: e.ValidUntil, Status: string(e.StatusAt(h.uc.Now())),
		RevokedAt: e.RevokedAt, RevokedBy: e.RevokedBy, CreatedAt: e.CreatedAt,
	}
}

// grantRequest is the body of POST: validFrom defaults to now, validUntil to no end, currency to
// every currency.
type grantRequest struct {
	CustomerID string     `json:"customerId"`
	Currency   string     `json:"currency"`
	Reason     string     `json:"reason"`
	ValidFrom  time.Time  `json:"validFrom"`
	ValidUntil *time.Time `json:"validUntil"`
}

func (h *ExemptionHandler) list(w http.ResponseWriter, r *http.Request, _ string) {
	q, err := listQuery(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
		return
	}
	got, total, err := h.uc.List(r.Context(), q)
	if errors.Is(err, domain.ErrInvalidExemption) {
		writeError(w, http.StatusBadRequest, "badRequest", strings.TrimPrefix(err.Error(), domain.ErrInvalidExemption.Error()+": "))
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	out := make([]exemptionBody, 0, len(got))
	for _, e := range got {
		out = append(out, h.body(e))
	}
	// TMF convention (as service-inventory): X-Total-Count is every match, X-Result-Count the size of this page.
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

// listQuery reads the filters and the page of GET: customerId, status, limit and offset.
func listQuery(v url.Values) (ports.ExemptionQuery, error) {
	q := ports.ExemptionQuery{CustomerID: v.Get("customerId"), Status: domain.ExemptionStatus(v.Get("status"))}
	var err error
	if q.Limit, err = intParam(v, "limit"); err != nil {
		return q, err
	}
	if v.Has("limit") && q.Limit < 1 {
		return q, errors.New("limit must be at least 1 (omit it for the default page)")
	}
	q.Offset, err = intParam(v, "offset")
	return q, err
}

// intParam reads an optional integer query parameter (0 when absent).
func intParam(v url.Values, name string) (int, error) {
	raw := v.Get(name)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", name)
	}
	return n, nil
}

func (h *ExemptionHandler) grant(w http.ResponseWriter, r *http.Request, actor string) {
	var req grantRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "badRequest", "the body is not a valid exemption: "+err.Error())
		return
	}
	e, err := h.uc.Grant(r.Context(), actor, ports.ExemptionGrant{
		CustomerID: req.CustomerID, Currency: req.Currency, Reason: req.Reason, ValidFrom: req.ValidFrom, ValidUntil: req.ValidUntil,
	})
	if errors.Is(err, domain.ErrInvalidExemption) {
		writeError(w, http.StatusBadRequest, "badRequest", strings.TrimPrefix(err.Error(), domain.ErrInvalidExemption.Error()+": "))
		return
	}
	if errors.Is(err, domain.ErrCustomerErased) {
		writeError(w, http.StatusConflict, "conflict", "the customer has been erased: no exemption can be granted")
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	w.Header().Set("Location", ExemptionsPath+"/"+e.ID)
	writeJSON(w, http.StatusCreated, h.body(e))
}

func (h *ExemptionHandler) revoke(w http.ResponseWriter, r *http.Request, actor string) {
	e, err := h.uc.Revoke(r.Context(), actor, r.PathValue("id"))
	if errors.Is(err, domain.ErrExemptionNotFound) {
		writeError(w, http.StatusNotFound, "notFound", "no such exemption")
		return
	}
	if err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, h.body(e))
}

// internal answers 500 with no detail; the error is logged.
func (h *ExemptionHandler) internal(w http.ResponseWriter, r *http.Request, err error) {
	h.log.ErrorContext(r.Context(), "credit exemption request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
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
