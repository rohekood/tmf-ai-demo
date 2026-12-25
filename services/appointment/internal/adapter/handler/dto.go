package handler

import (
	"github.com/google/uuid"

	"time"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

type periodDTO struct {
	StartDateTime string `json:"startDateTime,omitempty"`
	EndDateTime   string `json:"endDateTime,omitempty"`
}

type timeSlotDTO struct {
	ValidFor periodDTO `json:"validFor"`
}

// refDTO is a TMF reference (relatedParty, relatedEntity, relatedPlace, appointment).
type refDTO struct {
	ID           string `json:"id,omitempty"`
	Href         string `json:"href,omitempty"`
	Role         string `json:"role,omitempty"`
	ReferredType string `json:"@referredType,omitempty"`
	// City and Postcode are used on relatedPlace only (an extension to TMF646's place): the coarse
	// area a technician must cover. They are never decoded from, or resolved through, the id.
	City     string `json:"city,omitempty"`
	Postcode string `json:"postcode,omitempty"`
}

// place is the area a relatedPlace names (the zero Place when there is none).
func (r *refDTO) place() domain.Place {
	if r == nil {
		return domain.Place{}
	}
	return domain.Place{City: r.City, Postcode: r.Postcode}
}

// searchDTO is a TMF646 SearchTimeSlot, both the request and the answer. Only the first
// requestedTimeSlot is searched.
type searchDTO struct {
	ID                string        `json:"id,omitempty"`
	Status            string        `json:"status,omitempty"`
	SearchDate        string        `json:"searchDate,omitempty"`
	RequestedTimeSlot []timeSlotDTO `json:"requestedTimeSlot"`
	AvailableTimeSlot []timeSlotDTO `json:"availableTimeSlot"`
	RelatedPlace      *refDTO       `json:"relatedPlace,omitempty"`
	Type              string        `json:"@type,omitempty"`
}

func (in searchDTO) toRequest() (ports.SearchRequest, bool) {
	req := ports.SearchRequest{Place: in.RelatedPlace.place()}
	if len(in.RequestedTimeSlot) == 0 {
		return req, true
	}
	from, ok1 := parseTime(in.RequestedTimeSlot[0].ValidFor.StartDateTime, true)
	to, ok2 := parseTime(in.RequestedTimeSlot[0].ValidFor.EndDateTime, true)
	return ports.SearchRequest{From: from, To: to, Place: in.RelatedPlace.place()}, ok1 && ok2
}

func searchResult(in searchDTO, slots []ports.AvailableSlot, now time.Time) searchDTO {
	out := searchDTO{
		ID: uuid.NewString(), Status: "done", SearchDate: now.UTC().Format(time.RFC3339),
		RequestedTimeSlot: in.RequestedTimeSlot, RelatedPlace: in.RelatedPlace, Type: "SearchTimeSlot",
		AvailableTimeSlot: make([]timeSlotDTO, len(slots)),
	}
	if out.RequestedTimeSlot == nil {
		out.RequestedTimeSlot = []timeSlotDTO{}
	}
	for i, s := range slots {
		out.AvailableTimeSlot[i] = timeSlotDTO{ValidFor: period(s.Start, s.End)}
	}
	return out
}

// appointmentDTO is a TMF646 Appointment, both the request and the answer.
type appointmentDTO struct {
	ID            string    `json:"id,omitempty"`
	Href          string    `json:"href,omitempty"`
	Status        string    `json:"status,omitempty"`
	CreationDate  string    `json:"creationDate,omitempty"`
	LastUpdate    string    `json:"lastUpdate,omitempty"`
	ValidFor      periodDTO `json:"validFor"`
	RelatedParty  []refDTO  `json:"relatedParty,omitempty"`
	RelatedEntity []refDTO  `json:"relatedEntity,omitempty"`
	RelatedPlace  *refDTO   `json:"relatedPlace,omitempty"`
	Type          string    `json:"@type,omitempty"`
}

const (
	roleCustomer   = "customer"
	roleTechnician = "technician"
	roleOrder      = "productOrder"
	roleWorkOrder  = "workOrder"
)

func (in appointmentDTO) toRequest() (ports.BookingRequest, bool) {
	start, ok1 := parseTime(in.ValidFor.StartDateTime, false)
	end, ok2 := parseTime(in.ValidFor.EndDateTime, false)
	req := ports.BookingRequest{Start: start, End: end}
	for _, p := range in.RelatedParty {
		switch p.Role {
		case roleTechnician:
			req.TechnicianID = p.ID
		case roleCustomer:
			req.CustomerID = p.ID
		}
	}
	for _, e := range in.RelatedEntity {
		if e.Role == roleOrder {
			req.OrderID = e.ID
		}
	}
	if in.RelatedPlace != nil {
		req.PlaceID = in.RelatedPlace.ID
		req.Place = in.RelatedPlace.place()
	}
	return req, ok1 && ok2
}

// appointmentPatchDTO is the merge patch of an appointment: cancel or reschedule.
type appointmentPatchDTO struct {
	Status       string     `json:"status"`
	ValidFor     *periodDTO `json:"validFor"`
	RelatedParty []refDTO   `json:"relatedParty"`
}

func (in appointmentPatchDTO) toReschedule() (ports.RescheduleRequest, bool) {
	start, ok1 := parseTime(in.ValidFor.StartDateTime, false)
	end, ok2 := parseTime(in.ValidFor.EndDateTime, false)
	req := ports.RescheduleRequest{Start: start, End: end}
	for _, p := range in.RelatedParty {
		if p.Role == roleTechnician {
			req.TechnicianID = p.ID
		}
	}
	return req, ok1 && ok2
}

func fromAppointment(a *domain.Appointment) appointmentDTO {
	out := appointmentDTO{
		ID: a.ID, Href: AppointmentPath + "/" + a.ID, Status: a.Status,
		CreationDate: a.CreatedAt.UTC().Format(time.RFC3339), LastUpdate: a.UpdatedAt.UTC().Format(time.RFC3339),
		ValidFor: period(a.Start, a.End), Type: "Appointment",
		RelatedParty: []refDTO{{ID: a.TechnicianID, Role: roleTechnician}},
	}
	if a.CustomerID != "" {
		out.RelatedParty = append(out.RelatedParty, refDTO{ID: a.CustomerID, Role: roleCustomer})
	}
	if a.OrderID != "" {
		out.RelatedEntity = append(out.RelatedEntity, refDTO{ID: a.OrderID, Role: roleOrder})
	}
	if a.WorkOrderID != "" {
		out.RelatedEntity = append(out.RelatedEntity, refDTO{
			ID: a.WorkOrderID, Href: WorkOrderPath + "/" + a.WorkOrderID, Role: roleWorkOrder, ReferredType: "WorkOrder",
		})
	}
	if a.PlaceID != "" || !a.Place.IsZero() {
		out.RelatedPlace = &refDTO{ID: a.PlaceID, City: a.Place.City, Postcode: a.Place.Postcode}
	}
	return out
}

// workOrderDTO is a TMF697 WorkOrder.
type workOrderDTO struct {
	ID                      string   `json:"id"`
	Href                    string   `json:"href"`
	State                   string   `json:"state"`
	Category                string   `json:"category"`
	RequestedStartDate      string   `json:"requestedStartDate"`
	RequestedCompletionDate string   `json:"requestedCompletionDate"`
	CompletionDate          string   `json:"completionDate,omitempty"`
	Appointment             refDTO   `json:"appointment"`
	RelatedParty            []refDTO `json:"relatedParty"`
	RelatedEntity           []refDTO `json:"relatedEntity,omitempty"`
	Type                    string   `json:"@type"`
}

func fromWorkOrder(w *domain.WorkOrder) workOrderDTO {
	out := workOrderDTO{
		ID: w.ID, Href: WorkOrderPath + "/" + w.ID, State: w.State, Category: w.WorkType,
		RequestedStartDate:      w.ScheduledStart.UTC().Format(time.RFC3339),
		RequestedCompletionDate: w.ScheduledEnd.UTC().Format(time.RFC3339),
		Appointment:             refDTO{ID: w.AppointmentID, Href: AppointmentPath + "/" + w.AppointmentID, ReferredType: "Appointment"},
		RelatedParty:            []refDTO{{ID: w.TechnicianID, Role: roleTechnician}},
		Type:                    "WorkOrder",
	}
	if w.CompletedAt != nil {
		out.CompletionDate = w.CompletedAt.UTC().Format(time.RFC3339)
	}
	if w.OrderID != "" {
		out.RelatedEntity = []refDTO{{ID: w.OrderID, Role: roleOrder}}
	}
	return out
}

func period(start, end time.Time) periodDTO {
	return periodDTO{StartDateTime: start.UTC().Format(time.RFC3339), EndDateTime: end.UTC().Format(time.RFC3339)}
}

// parseTime reads an RFC 3339 time. An empty string is the zero time when optional and invalid
// when not.
func parseTime(s string, optional bool) (time.Time, bool) {
	if s == "" {
		return time.Time{}, optional
	}
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}
