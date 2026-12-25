package handler

import (
	"net/http"
	"strings"
	"time"

	"tmf/services/appointment/internal/core/domain"
)

// The technician resource is an extension, not TMF: TMF697 has no technician (a work order only
// carries a relatedParty of role technician) and TMF646 has no shift or area model. It is the admin
// API of the availability data slot search reads. It is unauthenticated, like the rest of the
// service, until gap-025-appointment-api-auth.

func (h *Handler) registerTechnicians(mux *http.ServeMux) {
	mux.HandleFunc("GET "+TechnicianPath, h.listTechnicians)
	mux.HandleFunc("POST "+TechnicianPath, h.createTechnician)
	mux.HandleFunc("GET "+TechnicianPath+"/{id}", h.getTechnician)
	mux.HandleFunc("PUT "+TechnicianPath+"/{id}", h.putTechnician)
}

// shiftDTO is one weekly window: dayOfWeek monday to sunday, times HH:MM in UTC.
type shiftDTO struct {
	DayOfWeek string `json:"dayOfWeek"`
	StartTime string `json:"startTime"`
	EndTime   string `json:"endTime"`
}

// technicianDTO is a technician with their weekly shifts and coverage areas (a city, a postcode
// or "*", compared without case or spaces).
type technicianDTO struct {
	ID           string     `json:"id"`
	Href         string     `json:"href,omitempty"`
	Name         string     `json:"name"`
	Shift        []shiftDTO `json:"shift"`
	CoverageArea []string   `json:"coverageArea"`
	Type         string     `json:"@type,omitempty"`
}

var weekdayNames = []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}

func (in technicianDTO) toDomain() (domain.Technician, error) {
	t := domain.Technician{ID: in.ID, Name: in.Name, Areas: in.CoverageArea}
	for _, s := range in.Shift {
		day := -1
		for i, n := range weekdayNames {
			if strings.EqualFold(s.DayOfWeek, n) {
				day = i
			}
		}
		if day < 0 {
			return t, domain.Invalid("dayOfWeek must be monday to sunday")
		}
		from, err := domain.ParseClock(s.StartTime)
		if err != nil {
			return t, err
		}
		to, err := domain.ParseClock(s.EndTime)
		if err != nil {
			return t, err
		}
		t.Shifts = append(t.Shifts, domain.Shift{Weekday: time.Weekday(day), Start: from, End: to})
	}
	return t, nil
}

func fromTechnician(t *domain.Technician) technicianDTO {
	out := technicianDTO{
		ID: t.ID, Href: TechnicianPath + "/" + t.ID, Name: t.Name, Type: "Technician",
		Shift: make([]shiftDTO, len(t.Shifts)), CoverageArea: append([]string{}, t.Areas...),
	}
	for i, s := range t.Shifts {
		out.Shift[i] = shiftDTO{DayOfWeek: weekdayNames[s.Weekday], StartTime: domain.FormatClock(s.Start), EndTime: domain.FormatClock(s.End)}
	}
	return out
}

func (h *Handler) listTechnicians(w http.ResponseWriter, r *http.Request) {
	techs, err := h.svc.ListTechnicians(r.Context())
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]technicianDTO, len(techs))
	for i := range techs {
		out[i] = fromTechnician(&techs[i])
	}
	writePage(w, len(out), out)
}

func (h *Handler) getTechnician(w http.ResponseWriter, r *http.Request) {
	id, ok := technicianID(w, r)
	if !ok {
		return
	}
	t, err := h.svc.GetTechnician(r.Context(), id)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromTechnician(t))
}

// createTechnician adds a technician with the id the client chose.
func (h *Handler) createTechnician(w http.ResponseWriter, r *http.Request) {
	var in technicianDTO
	if !decodeBody(w, r, &in) {
		return
	}
	t, err := in.toDomain()
	if err != nil {
		writeFailure(w, err)
		return
	}
	created, err := h.svc.CreateTechnician(r.Context(), t)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", TechnicianPath+"/"+created.ID)
	writeJSON(w, http.StatusCreated, fromTechnician(created))
}

// putTechnician replaces the name, shifts and coverage areas of a technician. A full replace, not a
// merge patch: the lists are small and a replace has no read-modify-write window to lose an update in.
func (h *Handler) putTechnician(w http.ResponseWriter, r *http.Request) {
	id, ok := technicianID(w, r)
	if !ok {
		return
	}
	var in technicianDTO
	if !decodeBody(w, r, &in) {
		return
	}
	if in.ID != "" && in.ID != id {
		writeError(w, http.StatusBadRequest, "invalidBody", "the id in the body is not the id in the path")
		return
	}
	in.ID = id
	t, err := in.toDomain()
	if err != nil {
		writeFailure(w, err)
		return
	}
	updated, err := h.svc.UpdateTechnician(r.Context(), t)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromTechnician(updated))
}

// technicianID returns the {id} path value when it has the shape of a technician id; any other
// value names nothing (404).
func technicianID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !domain.ValidTechnicianID(id) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return "", false
	}
	return id, true
}
