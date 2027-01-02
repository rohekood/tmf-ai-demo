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
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	// searchTimeSlotPath, appointmentPath: the TMF646 resources of services/appointment.
	searchTimeSlotPath = "/tmf-api/appointment/v4/searchTimeSlot"
	appointmentPath    = "/tmf-api/appointment/v4/appointment"

	roleProductOrder = "productOrder"

	appointmentTimeout = 10 * time.Second
	// maxAppointmentBody bounds what is read back from the appointment service and from the caller.
	maxAppointmentBody = 1 << 20
	maxPlaceLen        = 100
)

// orderStatesThatTakeAnInstallation are the product order states an installation slot may be
// offered for: the checkout saga has stored the order and is not under review or finished badly.
// A held order waits for a credit decision, a cancelled or rejected one is over.
var orderStatesThatTakeAnInstallation = map[string]bool{"acknowledged": true, "inProgress": true, "completed": true}

// MeAppointmentHandler serves the caller's installation appointment of one of their own product
// orders (/api/me/orders/{id}/appointment[/slots]).
//
// Appointment Management answers a bearer token only (appointment:read:any to search and read,
// appointment:create:any to book, appointment:update:any to reschedule and cancel) and cannot check that an order named in a booking is the
// customer's: the BFF calls it as itself with its own service credential (SetTokenSource), never
// with the caller's token, and is the enforcement point: the order is first read from Order Management and only an
// order whose customer is the caller's (the customer resolved from the verified email claim, never
// from the request) is served; another customer's order, an unowned one and an unknown id all
// answer the same 404. The booking carries the caller's customer id and the order id, so an
// appointment is always tied to the order it was booked for. Appointment Management must stay
// reachable only from the BFF (a network policy), as the credential is broad.
//
// The caller's city and postcode (the area a technician must cover) pass to the appointment
// service and nowhere else: they are never logged. The reply to the browser carries the slot and
// the status only, never a technician or a place.
type MeAppointmentHandler struct {
	orders  *MeOrderHandler
	baseURL string
	client  *http.Client
	tokens  TokenSource
}

// NewMeAppointmentHandler returns a MeAppointmentHandler over the order handler (which reads and
// owner-checks the order), off until Enable is called.
func NewMeAppointmentHandler(orders *MeOrderHandler) *MeAppointmentHandler {
	return &MeAppointmentHandler{orders: orders, client: &http.Client{}}
}

// SetTokenSource sets the service credential presented to Appointment Management; without one the
// BFF fails closed: no call is sent to Appointment Management.
func (h *MeAppointmentHandler) SetTokenSource(ts TokenSource) { h.tokens = ts }

// Enable sets Appointment Management's base URL; empty leaves the routes off.
func (h *MeAppointmentHandler) Enable(baseURL string) { h.baseURL = baseURL }

// RegisterRoutes registers the routes when an Appointment Management URL, an Order Management URL
// (the ownership check needs the order) and the service token source are all configured; without
// the token source the routes stay off (and a warning is logged) rather than answer every call
// with an error. They are not in the public allowlist, so the auth middleware requires a valid JWT.
func (h *MeAppointmentHandler) RegisterRoutes(mux *http.ServeMux) {
	if h.baseURL == "" || h.orders.baseURL == "" {
		return
	}
	if h.tokens == nil {
		slog.Warn("appointment routes not enabled: no service token source for Appointment Management")
		return
	}
	mux.HandleFunc("POST /api/me/orders/{id}/appointment/slots", h.Slots)
	mux.HandleFunc("GET /api/me/orders/{id}/appointment", h.Get)
	mux.HandleFunc("POST /api/me/orders/{id}/appointment", h.Book)
	mux.HandleFunc("POST /api/me/orders/{id}/appointment/reschedule", h.Reschedule)
	mux.HandleFunc("POST /api/me/orders/{id}/appointment/cancel", h.Cancel)
}

type slotJSON struct {
	StartDateTime string `json:"startDateTime"`
	EndDateTime   string `json:"endDateTime"`
}

type appointmentJSON struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	StartDateTime string `json:"startDateTime"`
	EndDateTime   string `json:"endDateTime"`
	// place is the area the appointment was booked for; never sent to the customer.
	place placeBody
}

type placeBody struct {
	City     string `json:"city"`
	Postcode string `json:"postcode"`
}

func (p placeBody) valid() bool {
	return utf8.RuneCountInString(p.City) <= maxPlaceLen && utf8.RuneCountInString(p.Postcode) <= maxPlaceLen
}

// relatedPlace is the TMF646 relatedPlace of a request, nil when the caller named no area.
func (p placeBody) relatedPlace() map[string]string {
	if p.City == "" && p.Postcode == "" {
		return nil
	}
	m := map[string]string{}
	if p.City != "" {
		m["city"] = p.City
	}
	if p.Postcode != "" {
		m["postcode"] = p.Postcode
	}
	return m
}

// authorize resolves the order of the path and proves it is the caller's: ok is false once the
// response was written (400 for a malformed id, 404 for an order that is not the caller's, 502
// when Order Management fails). state is the order's own state.
func (h *MeAppointmentHandler) authorize(w http.ResponseWriter, r *http.Request) (orderID, customerID, state string, ok bool) {
	parsed, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeBadRequest(w, "id must be a UUID")
		return "", "", "", false
	}
	orderID = parsed.String()
	customerID, found, ok := h.orders.me.resolveCallerCustomerID(w, r)
	if !ok {
		return "", "", "", false
	}
	if !found {
		writeOrderNotFound(w)
		return "", "", "", false
	}
	body, status, err := h.orders.fetch(r.Context(), orderID)
	if err == nil && status != http.StatusOK && status != http.StatusNotFound {
		err = errors.New("order management answered " + http.StatusText(status))
	}
	if err != nil {
		writeOrderUpstreamFailure(w, err)
		return "", "", "", false
	}
	if status == http.StatusNotFound || !orderOwnedBy(body, customerID) {
		writeOrderNotFound(w)
		return "", "", "", false
	}
	var o struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(body, &o) // owned means it parsed
	return orderID, customerID, o.State, true
}

// authorizeSchedulable is authorize plus the rule that the order's state takes an installation.
func (h *MeAppointmentHandler) authorizeSchedulable(w http.ResponseWriter, r *http.Request) (orderID, customerID string, ok bool) {
	orderID, customerID, state, ok := h.authorize(w, r)
	if !ok {
		return "", "", false
	}
	if !orderStatesThatTakeAnInstallation[state] {
		writeAppointmentConflict(w, "An installation cannot be scheduled for this order.")
		return "", "", false
	}
	return orderID, customerID, true
}

// readPlace reads the optional {city, postcode} body; ok is false once a 400 was written.
func readPlace(w http.ResponseWriter, r *http.Request) (placeBody, bool) {
	var p placeBody
	if !decodeBody(w, r, &p) || !p.valid() {
		writeBadRequest(w, "city and postcode are at most 100 characters")
		return placeBody{}, false
	}
	return p, true
}

// decodeBody decodes a JSON object body into v; an empty body leaves v as it is. It reports false
// for a body that is too large or not JSON (the caller then answers 400).
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAppointmentBody))
	if err != nil {
		return false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return true
	}
	return json.Unmarshal(raw, v) == nil
}

// Slots answers POST /api/me/orders/{id}/appointment/slots {city?, postcode?} with the free slots
// (SearchTimeSlot) for the area. When the order already has a live appointment the search is for
// the place it was booked for, whatever the body names: a technician must cover the booked place
// (Reschedule refuses any other), so a retyped or mistyped area would only offer slots that fail.
func (h *MeAppointmentHandler) Slots(w http.ResponseWriter, r *http.Request) {
	orderID, _, ok := h.authorizeSchedulable(w, r)
	if !ok {
		return
	}
	place, ok := readPlace(w, r)
	if !ok {
		return
	}
	live, ok := h.liveAppointment(w, r.Context(), orderID)
	if !ok {
		return
	}
	if live != nil {
		place = live.place
	}
	req := map[string]any{}
	if rp := place.relatedPlace(); rp != nil {
		req["relatedPlace"] = rp
	}
	// Marshalling maps of strings cannot fail.
	payload, _ := json.Marshal(req)
	body, status, err := h.call(r.Context(), http.MethodPost, searchTimeSlotPath, payload)
	if err != nil || status != http.StatusOK && status != http.StatusCreated {
		writeAppointmentUpstreamFailure(w, err, status)
		return
	}
	var res struct {
		AvailableTimeSlot []struct {
			ValidFor slotJSON `json:"validFor"`
		} `json:"availableTimeSlot"`
	}
	if json.Unmarshal(body, &res) != nil {
		writeAppointmentUpstreamFailure(w, errors.New("unreadable search reply"), status)
		return
	}
	slots := make([]slotJSON, 0, len(res.AvailableTimeSlot))
	for _, s := range res.AvailableTimeSlot {
		slots = append(slots, s.ValidFor)
	}
	writeJSON(w, http.StatusOK, map[string]any{"slots": slots})
}

// Get answers GET /api/me/orders/{id}/appointment with the order's live (not cancelled)
// appointment, or {"appointment": null} when it has none.
func (h *MeAppointmentHandler) Get(w http.ResponseWriter, r *http.Request) {
	orderID, _, _, ok := h.authorize(w, r)
	if !ok {
		return
	}
	a, ok := h.liveAppointment(w, r.Context(), orderID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"appointment": a})
}

// liveAppointment reads the order's appointments and returns the first that is not cancelled (nil
// when there is none). ok is false once a 502 was written.
func (h *MeAppointmentHandler) liveAppointment(w http.ResponseWriter, ctx context.Context, orderID string) (*appointmentJSON, bool) {
	q := url.Values{"relatedEntity.id": {orderID}, "limit": {"100"}}
	body, status, err := h.call(ctx, http.MethodGet, appointmentPath+"?"+q.Encode(), nil)
	if err != nil || status != http.StatusOK {
		writeAppointmentUpstreamFailure(w, err, status)
		return nil, false
	}
	var list []struct {
		ID           string    `json:"id"`
		Status       string    `json:"status"`
		ValidFor     slotJSON  `json:"validFor"`
		RelatedPlace placeBody `json:"relatedPlace"`
	}
	if json.Unmarshal(body, &list) != nil {
		writeAppointmentUpstreamFailure(w, errors.New("unreadable appointment list"), status)
		return nil, false
	}
	for _, a := range list {
		if a.Status != "cancelled" {
			return &appointmentJSON{ID: a.ID, Status: a.Status, StartDateTime: a.ValidFor.StartDateTime, EndDateTime: a.ValidFor.EndDateTime, place: a.RelatedPlace}, true
		}
	}
	return nil, true
}

// Book answers POST /api/me/orders/{id}/appointment {startDateTime, endDateTime, city?, postcode?}:
// it books the slot for the caller and the order. 409 when the order already has an appointment,
// when its state takes none, or when the slot is gone (another customer was first).
func (h *MeAppointmentHandler) Book(w http.ResponseWriter, r *http.Request) {
	orderID, customerID, ok := h.authorizeSchedulable(w, r)
	if !ok {
		return
	}
	var in struct {
		placeBody
		StartDateTime string `json:"startDateTime"`
		EndDateTime   string `json:"endDateTime"`
	}
	if !decodeBody(w, r, &in) || !in.valid() || !validInstant(in.StartDateTime) || !validInstant(in.EndDateTime) {
		writeBadRequest(w, "startDateTime and endDateTime (RFC 3339) are required; city and postcode are at most 100 characters")
		return
	}
	existing, ok := h.liveAppointment(w, r.Context(), orderID)
	if !ok {
		return
	}
	if existing != nil {
		writeAppointmentConflict(w, "This order already has an installation appointment.")
		return
	}
	req := map[string]any{
		"validFor":      map[string]string{"startDateTime": in.StartDateTime, "endDateTime": in.EndDateTime},
		"relatedParty":  []map[string]string{{"id": customerID, "role": customerRole}},
		"relatedEntity": []map[string]string{{"id": orderID, "role": roleProductOrder}},
	}
	if rp := in.relatedPlace(); rp != nil {
		req["relatedPlace"] = rp
	}
	payload, _ := json.Marshal(req)
	body, status, err := h.call(r.Context(), http.MethodPost, appointmentPath, payload)
	switch {
	case err == nil && status == http.StatusConflict && errorCode(body) == "orderAlreadyBooked":
		// The service's unique index caught a booking that raced this one past the check above.
		writeAppointmentConflict(w, "This order already has an installation appointment.")
		return
	case err == nil && (status == http.StatusConflict || status == http.StatusBadRequest):
		// 409: another booking took the slot; 400: it is not (or no longer) an offered slot.
		writeAppointmentConflict(w, "That time slot is no longer available. Choose another.")
		return
	case err != nil || status != http.StatusCreated:
		writeAppointmentUpstreamFailure(w, err, status)
		return
	}
	var created struct {
		ID       string   `json:"id"`
		Status   string   `json:"status"`
		ValidFor slotJSON `json:"validFor"`
	}
	if json.Unmarshal(body, &created) != nil || created.ID == "" {
		writeAppointmentUpstreamFailure(w, errors.New("unreadable booking reply"), status)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"appointment": appointmentJSON{
		ID: created.ID, Status: created.Status, StartDateTime: created.ValidFor.StartDateTime, EndDateTime: created.ValidFor.EndDateTime,
	}})
}

// errorCode is the code of a TMF error body from the appointment service, "" when it has none.
func errorCode(body []byte) string {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Code
}

func validInstant(s string) bool {
	_, err := time.Parse(time.RFC3339, s)
	return err == nil
}

// call sends one request to Appointment Management and returns the body and status. A nil payload
// sends no body.
func (h *MeAppointmentHandler) call(ctx context.Context, method, pathAndQuery string, payload []byte) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, appointmentTimeout)
	defer cancel()
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.baseURL+pathAndQuery, rd)
	if err != nil {
		return nil, 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := setBearer(ctx, req, h.tokens); err != nil {
		return nil, 0, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAppointmentBody))
	return body, resp.StatusCode, err
}

func writeAppointmentConflict(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusConflict, rpcFailureBody{Error: msg, CorrelationID: uuid.New().String()})
}

// writeAppointmentUpstreamFailure answers a generic 502; only the status (never a body, which may
// echo the request's place) is logged.
func writeAppointmentUpstreamFailure(w http.ResponseWriter, err error, status int) {
	id := uuid.New().String()
	if err != nil {
		slog.Error("appointment request failed", "correlation_id", id, "error", err)
	} else {
		slog.Error("appointment request failed", "correlation_id", id, "upstream_status", status)
	}
	writeJSON(w, http.StatusBadGateway, rpcFailureBody{Error: "Failed to reach the appointment service. Reference: " + id, CorrelationID: id})
}
