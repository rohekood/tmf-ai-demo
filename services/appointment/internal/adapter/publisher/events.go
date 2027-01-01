package publisher

import (
	"time"

	"tmf/services/appointment/internal/core/domain"
)

// The event bodies carry opaque ids and the slot, never a name or a street address.

type appointmentEvent struct {
	Appointment appointmentPayload `json:"appointment"`
}

type appointmentPayload struct {
	ID           string    `json:"id"`
	Status       string    `json:"status"`
	TechnicianID string    `json:"technicianId"`
	StartTime    time.Time `json:"startDateTime"`
	EndTime      time.Time `json:"endDateTime"`
	CustomerID   string    `json:"customerId,omitempty"`
	OrderID      string    `json:"productOrderId,omitempty"`
	PlaceID      string    `json:"placeId,omitempty"`
	WorkOrderID  string    `json:"workOrderId,omitempty"`
}

// rescheduledEvent is the appointment as it is now and where it was.
type rescheduledEvent struct {
	Appointment appointmentPayload `json:"appointment"`
	Previous    previousPayload    `json:"previous"`
}

type previousPayload struct {
	TechnicianID string    `json:"technicianId"`
	StartTime    time.Time `json:"startDateTime"`
	EndTime      time.Time `json:"endDateTime"`
}

func toRescheduled(a, previous domain.Appointment) rescheduledEvent {
	return rescheduledEvent{
		Appointment: toAppointment(a).Appointment,
		Previous: previousPayload{
			TechnicianID: previous.TechnicianID, StartTime: previous.Start.UTC(), EndTime: previous.End.UTC(),
		},
	}
}

type workOrderEvent struct {
	WorkOrder workOrderPayload `json:"workOrder"`
}

type workOrderPayload struct {
	ID             string     `json:"id"`
	State          string     `json:"state"`
	Type           string     `json:"type"`
	AppointmentID  string     `json:"appointmentId"`
	TechnicianID   string     `json:"technicianId"`
	ScheduledStart time.Time  `json:"scheduledStartDateTime"`
	ScheduledEnd   time.Time  `json:"scheduledEndDateTime"`
	OrderID        string     `json:"productOrderId,omitempty"`
	CompletedAt    *time.Time `json:"completionDate,omitempty"`
}

// assignedEvent is the work order as it is now and the technician it left.
type assignedEvent struct {
	WorkOrder workOrderPayload `json:"workOrder"`
	Previous  struct {
		TechnicianID string `json:"technicianId"`
	} `json:"previous"`
}

func toAssigned(w domain.WorkOrder, previousTechnicianID string) assignedEvent {
	e := assignedEvent{WorkOrder: toWorkOrder(w).WorkOrder}
	e.Previous.TechnicianID = previousTechnicianID
	return e
}

func toAppointment(a domain.Appointment) appointmentEvent {
	return appointmentEvent{Appointment: appointmentPayload{
		ID: a.ID, Status: a.Status, TechnicianID: a.TechnicianID, StartTime: a.Start.UTC(), EndTime: a.End.UTC(),
		CustomerID: a.CustomerID, OrderID: a.OrderID, PlaceID: a.PlaceID, WorkOrderID: a.WorkOrderID,
	}}
}

func toWorkOrder(w domain.WorkOrder) workOrderEvent {
	p := workOrderPayload{
		ID: w.ID, State: w.State, Type: w.WorkType, AppointmentID: w.AppointmentID, TechnicianID: w.TechnicianID,
		ScheduledStart: w.ScheduledStart.UTC(), ScheduledEnd: w.ScheduledEnd.UTC(), OrderID: w.OrderID,
	}
	if w.CompletedAt != nil {
		t := w.CompletedAt.UTC()
		p.CompletedAt = &t
	}
	return workOrderEvent{WorkOrder: p}
}

// The top level field anonymised marks the cancel events of a visit cancelled by a customer erase:
// the erase's outbox scrub (repository outboxMatch) leaves the rows that carry it, they name nobody.

// anonymisedAppointmentEvent is the appointment body of evt.appointment.cancelled for an erase: the
// fields are listed one by one, so the customer, order and place cannot reach it.
type anonymisedAppointmentEvent struct {
	Appointment struct {
		ID           string    `json:"id"`
		Status       string    `json:"status"`
		TechnicianID string    `json:"technicianId"`
		StartTime    time.Time `json:"startDateTime"`
		EndTime      time.Time `json:"endDateTime"`
		WorkOrderID  string    `json:"workOrderId,omitempty"`
	} `json:"appointment"`
	Anonymised bool `json:"anonymised"`
}

func toAnonymisedAppointment(a domain.Appointment) anonymisedAppointmentEvent {
	var e anonymisedAppointmentEvent
	e.Appointment.ID, e.Appointment.Status, e.Appointment.TechnicianID = a.ID, a.Status, a.TechnicianID
	e.Appointment.StartTime, e.Appointment.EndTime, e.Appointment.WorkOrderID = a.Start.UTC(), a.End.UTC(), a.WorkOrderID
	e.Anonymised = true
	return e
}

// anonymisedWorkOrderEvent is the body of evt.workorder.cancelled for an erase: the work order
// without its product order id.
type anonymisedWorkOrderEvent struct {
	WorkOrder struct {
		ID             string    `json:"id"`
		State          string    `json:"state"`
		Type           string    `json:"type"`
		AppointmentID  string    `json:"appointmentId"`
		TechnicianID   string    `json:"technicianId"`
		ScheduledStart time.Time `json:"scheduledStartDateTime"`
		ScheduledEnd   time.Time `json:"scheduledEndDateTime"`
	} `json:"workOrder"`
	Anonymised bool `json:"anonymised"`
}

func toAnonymisedWorkOrder(w domain.WorkOrder) anonymisedWorkOrderEvent {
	var e anonymisedWorkOrderEvent
	e.WorkOrder.ID, e.WorkOrder.State, e.WorkOrder.Type = w.ID, w.State, w.WorkType
	e.WorkOrder.AppointmentID, e.WorkOrder.TechnicianID = w.AppointmentID, w.TechnicianID
	e.WorkOrder.ScheduledStart, e.WorkOrder.ScheduledEnd = w.ScheduledStart.UTC(), w.ScheduledEnd.UTC()
	e.Anonymised = true
	return e
}
