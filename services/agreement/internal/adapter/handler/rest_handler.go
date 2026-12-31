package handler

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

const (
	// BasePath is the TMF651 Agreement collection.
	BasePath = "/tmf-api/agreementManagement/v4/agreement"

	// orderPath is the TMF622 ProductOrder collection the agreement's order is read from.
	orderPath = "/tmf-api/productOrderingManagement/v4/productOrder/"

	// CustomerFilter is the TMF query parameter that lists one customer's agreements.
	CustomerFilter = "engagedParty.id"
	// OrderFilter lists the agreement of one product order.
	OrderFilter = "productOrder.id"

	defaultLimit = 100
	maxLimit     = 500

	// maxBody bounds a request body: a signature answer is a few fields.
	maxBody = 1 << 16
)

// RestHandler serves the TMF651 Agreement resource: read, and the signature answer as a PATCH.
// Agreements are created by the completion of an order (evt.order.management.completed), never
// through this API.
type RestHandler struct{ uc ports.AgreementUseCase }

// NewRestHandler returns a RestHandler over uc.
func NewRestHandler(uc ports.AgreementUseCase) *RestHandler { return &RestHandler{uc: uc} }

// Handler returns the routes: the collection, one agreement, and a JSON 404 for everything else.
func (h *RestHandler) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("PATCH "+BasePath+"/{id}", h.patch)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
	return mux
}

// agreement is the TMF651 representation of an agreement.
type agreement struct {
	ID            string          `json:"id"`
	Href          string          `json:"href"`
	Name          string          `json:"name"`
	AgreementType string          `json:"agreementType"`
	Status        string          `json:"status"`
	Version       int             `json:"version"`
	ValidFor      timePeriod      `json:"validFor"`
	EngagedParty  []relatedParty  `json:"engagedParty,omitempty"`
	Item          []agreementItem `json:"agreementItem"`
	Authorization []authorization `json:"agreementAuthorization"`
	ProductOrder  entityRef       `json:"productOrder"`
	CreatedDate   time.Time       `json:"createdDate"`
	Type          string          `json:"@type"`
}

type timePeriod struct {
	Start time.Time `json:"startDateTime"`
	End   time.Time `json:"endDateTime"`
}

type relatedParty struct {
	ID   string `json:"id"`
	Role string `json:"role"`
}

type ref struct {
	ID string `json:"id"`
}

type entityRef struct {
	ID   string `json:"id"`
	Href string `json:"href"`
}

type term struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

type agreementItem struct {
	ID              string `json:"id,omitempty"`
	ProductOffering []ref  `json:"productOffering,omitempty"`
	Terms           []term `json:"termOrCondition"`
}

type authorization struct {
	State          string     `json:"state"`
	Representation string     `json:"signatureRepresentation,omitempty"`
	Date           *time.Time `json:"date,omitempty"`
}

// fromDomain maps an agreement. Every item carries the agreement's terms (TMF651 attaches terms
// to items); an order without items yields one item that carries only the terms.
func fromDomain(a domain.Agreement) agreement {
	terms := make([]term, len(a.Terms))
	for i, t := range a.Terms {
		terms[i] = term{ID: t.ID, Description: t.Description}
	}
	items := make([]agreementItem, len(a.Items))
	for i, it := range a.Items {
		items[i] = agreementItem{ID: it.ID, Terms: terms}
		if it.OfferingID != "" {
			items[i].ProductOffering = []ref{{ID: it.OfferingID}}
		}
	}
	if len(items) == 0 {
		items = []agreementItem{{Terms: terms}}
	}
	out := agreement{
		ID: a.ID, Href: BasePath + "/" + a.ID, Name: a.Name, AgreementType: a.Type, Status: a.Status(),
		Version:       a.Version,
		ValidFor:      timePeriod{Start: a.ValidFrom, End: a.ValidUntil},
		Item:          items,
		Authorization: []authorization{{State: a.SignatureState, Representation: a.SignatureRepresentation, Date: a.SignedAt}},
		ProductOrder:  entityRef{ID: a.OrderID, Href: orderPath + a.OrderID},
		CreatedDate:   a.CreatedAt,
		Type:          "Agreement",
	}
	if a.CustomerID != "" {
		out.EngagedParty = []relatedParty{{ID: a.CustomerID, Role: "customer"}}
	}
	return out
}

func (h *RestHandler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	a, err := h.uc.GetAgreement(r.Context(), id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(a))
}

// patch answers the agreement's signature:
// {"agreementAuthorization":[{"state":"signed","signatureRepresentation":"digital"}]}. The state
// is signed or declined; the representation (digital or written) is optional. Nothing else of
// the agreement can be patched, so any other field is refused.
func (h *RestHandler) patch(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var body struct {
		Authorization []struct {
			State          string `json:"state"`
			Representation string `json:"signatureRepresentation"`
		} `json:"agreementAuthorization"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || len(body.Authorization) != 1 {
		writeError(w, http.StatusBadRequest, "badRequest",
			`the body must be {"agreementAuthorization":[{"state":"signed"|"declined","signatureRepresentation":"digital"|"written"}]}`)
		return
	}
	auth := body.Authorization[0]
	a, err := h.uc.SignAgreement(r.Context(), id, auth.State, auth.Representation)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(a))
}

func (h *RestHandler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	if order := q.Get(OrderFilter); order != "" && !isCanonicalUUID(order) {
		writeError(w, http.StatusBadRequest, "badRequest", OrderFilter+" must be a canonical UUID")
		return
	}
	agreements, err := h.uc.ListAgreements(r.Context(), ports.Filter{CustomerID: q.Get(CustomerFilter), OrderID: q.Get(OrderFilter)}, offset, limit)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]agreement, len(agreements))
	for i, a := range agreements {
		out[i] = fromDomain(a)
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

// isCanonicalUUID reports whether s is a UUID in its canonical form: 36 characters, lower-case
// hex with hyphens. uuid.Parse alone also accepts 32-hex, braced, urn:uuid and upper-case forms.
func isCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// pathID returns the {id} path value when it is a canonical UUID. Agreements are keyed by UUID
// (the service hands out canonical ones), so any other spelling names nothing: it answers 404
// here, before the use case, and never reaches the database (whose uuid column would reject it).
func pathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !isCanonicalUUID(id) {
		writeFailure(w, domain.ErrNotFound)
		return "", false
	}
	return id, true
}

func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", "agreement not found")
	case errors.Is(err, domain.ErrInvalidSignature):
		writeError(w, http.StatusBadRequest, "badRequest", err.Error())
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, http.StatusConflict, "invalidTransition", "the agreement was already signed or declined")
	case errors.Is(err, domain.ErrCustomerErased):
		writeError(w, http.StatusConflict, "customerErased", "the customer of the agreement has been erased: the record is kept anonymised and can no longer be signed or declined")
	case errors.Is(err, domain.ErrExpired):
		writeError(w, http.StatusConflict, "agreementExpired", "the agreement is past its validity and can no longer be signed or declined")
	default:
		slog.Error("agreement request failed", "error", err)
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
