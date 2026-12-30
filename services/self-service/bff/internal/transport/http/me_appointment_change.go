package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/google/uuid"
)

// liveAppointmentOf answers 404 and returns false when the order has no live appointment.
func (h *MeAppointmentHandler) liveAppointmentOf(w http.ResponseWriter, r *http.Request, orderID string) (*appointmentJSON, bool) {
	a, ok := h.liveAppointment(w, r.Context(), orderID)
	if !ok {
		return nil, false
	}
	if a == nil {
		writeJSON(w, http.StatusNotFound, rpcFailureBody{Error: "This order has no installation appointment.", CorrelationID: uuid.New().String()})
		return nil, false
	}
	return a, true
}

// Cancel answers POST /api/me/orders/{id}/appointment/cancel: it cancels the order's live
// appointment, which frees the technician's slot (the order may book another). The appointment is
// found through the order whose owner was just checked, never through an id from the caller. 404
// when the order has no live appointment, 409 when it can no longer be cancelled (the visit has
// started or is done).
func (h *MeAppointmentHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	orderID, _, _, ok := h.authorize(w, r)
	if !ok {
		return
	}
	a, ok := h.liveAppointmentOf(w, r, orderID)
	if !ok {
		return
	}
	h.change(w, r, a.ID, map[string]any{"status": "cancelled"},
		"This appointment can no longer be cancelled.")
}

// Reschedule answers POST /api/me/orders/{id}/appointment/reschedule {startDateTime, endDateTime}:
// it moves the order's live appointment to another offered slot (same appointment, the technician
// stays when free). 404 when the order has no live appointment; 409 when the slot is gone or not
// offered, or the visit can no longer be moved. The slots come from .../appointment/slots; the
// area a technician must cover is the one the appointment was booked for.
func (h *MeAppointmentHandler) Reschedule(w http.ResponseWriter, r *http.Request) {
	orderID, _, ok := h.authorizeSchedulable(w, r)
	if !ok {
		return
	}
	var in struct {
		StartDateTime string `json:"startDateTime"`
		EndDateTime   string `json:"endDateTime"`
	}
	if !decodeBody(w, r, &in) || !validInstant(in.StartDateTime) || !validInstant(in.EndDateTime) {
		writeBadRequest(w, "startDateTime and endDateTime (RFC 3339) are required")
		return
	}
	a, ok := h.liveAppointmentOf(w, r, orderID)
	if !ok {
		return
	}
	h.change(w, r, a.ID,
		map[string]any{"validFor": map[string]string{"startDateTime": in.StartDateTime, "endDateTime": in.EndDateTime}},
		"That time slot is no longer available, or the appointment can no longer be moved. Choose another.")
}

// change PATCHes the appointment (merge patch) and answers its new slot and status. Both a
// refusal of the transition (409) and a slot that is not offered (400) are the customer's 409 with
// conflictMsg; anything else is a generic 502.
func (h *MeAppointmentHandler) change(w http.ResponseWriter, r *http.Request, appointmentID string, patch map[string]any, conflictMsg string) {
	payload, _ := json.Marshal(patch) // a map of strings cannot fail to marshal
	body, status, err := h.call(r.Context(), http.MethodPatch, appointmentPath+"/"+url.PathEscape(appointmentID), payload)
	switch {
	case err == nil && (status == http.StatusConflict || status == http.StatusBadRequest):
		writeAppointmentConflict(w, conflictMsg)
		return
	case err != nil || status != http.StatusOK:
		writeAppointmentUpstreamFailure(w, err, status)
		return
	}
	var changed struct {
		ID       string   `json:"id"`
		Status   string   `json:"status"`
		ValidFor slotJSON `json:"validFor"`
	}
	if json.Unmarshal(body, &changed) != nil || changed.ID == "" {
		writeAppointmentUpstreamFailure(w, errors.New("unreadable appointment reply"), status)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"appointment": appointmentJSON{
		ID: changed.ID, Status: changed.Status, StartDateTime: changed.ValidFor.StartDateTime, EndDateTime: changed.ValidFor.EndDateTime,
	}})
}
