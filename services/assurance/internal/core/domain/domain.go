// Package domain is the model of Assurance: the TMF621 trouble ticket that is opened when an order
// fails or is held, and its status machine. It has no dependency on the database, the broker or HTTP.
package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Errors the adapters map: ErrNotFound is a 404, ErrInvalidRequest a 400 (an invalid event is
// dead-lettered), ErrInvalidTransition a 409.
var (
	ErrNotFound          = errors.New("not found")
	ErrInvalidRequest    = errors.New("invalid request")
	ErrInvalidTransition = errors.New("invalid status transition")
)

// Routing keys. The two events are consumed (q.assurance.service from ex.domain.service,
// q.assurance.order from ex.domain.order, scripts/rabbitmq/definitions.json); the ticket events are
// published to ex.domain.assurance.
const (
	EvtServiceOrderStateChanged = "evt.service.order.state.changed"
	EvtOrderManagementHeld      = "evt.order.management.held"
	// EvtServiceOrderJeopardyAlertCreated is the TMF641 ServiceOrderJeopardyAlert of a compensating
	// deactivation that failed or was abandoned (consumed from q.assurance.service.alert).
	EvtServiceOrderJeopardyAlertCreated = "evt.service.order.jeopardy.alert.created"

	// JeopardyCompensationFailed is the jeopardyType of the alert that opens a ticket.
	JeopardyCompensationFailed = "compensationFailed"

	// ServiceOrderFailed is the state of a service order that opens a ticket.
	ServiceOrderFailed = "failed"

	EvtTicketCreated  = "evt.troubleticket.created"
	EvtTicketResolved = "evt.troubleticket.resolved"
	// EvtTicketSLABreached is published once for a ticket still open when its due date passed.
	EvtTicketSLABreached = "evt.troubleticket.sla.breached"
)

// Ticket statuses (TMF621 TroubleTicketStatusType, the subset of this slice). A ticket is
// acknowledged when opened, inProgress once somebody works on it, resolved with a resolution,
// then closed; it can be cancelled before it is resolved. closed and cancelled are final, and a
// resolved ticket is never reopened: its resolution has been announced already, and a second
// resolution would announce it twice (and resume the process twice).
const (
	StatusAcknowledged = "acknowledged"
	StatusInProgress   = "inProgress"
	StatusResolved     = "resolved"
	StatusClosed       = "closed"
	StatusCancelled    = "cancelled"
)

var transitions = map[string][]string{
	StatusAcknowledged: {StatusInProgress, StatusResolved, StatusCancelled},
	StatusInProgress:   {StatusResolved, StatusCancelled},
	StatusResolved:     {StatusClosed},
}

// CanTransition reports whether the status machine allows from -> to.
func CanTransition(from, to string) bool {
	for _, s := range transitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// Where a ticket came from.
const (
	SourceServiceOrderFailed = "serviceOrderFailed"
	SourceOrderHeld          = "orderHeld"
	SourceManual             = "manual"
	// SourceCompensationAlert is a configuration a compensating deactivation left on the network.
	SourceCompensationAlert = "compensationAlert"
)

// The resolutionCodes of a credit review ticket (source orderHeld): the review decision Order Management
// applies to the held order when the ticket is resolved (evt.troubleticket.resolved).
const (
	ResolutionApproved = "approved"
	ResolutionRejected = "rejected"
)

// Severities (TMF621 severity, lower case).
const (
	SeverityMinor    = "minor"
	SeverityMajor    = "major"
	SeverityCritical = "critical"
)

// Ticket types of the tickets this service opens itself.
const (
	TypeFulfilmentFallout = "fulfilmentFallout"
	TypeCreditReview      = "creditReview"
	TypeGeneral           = "general"
	// TypeCompensationFailed is the ticket of a configuration left on the network.
	TypeCompensationFailed = "compensationFailed"
)

// Limits of a request: opaque ids and free text are bounded so a hostile client cannot fill the tables.
const (
	maxIDLen          = 128
	maxNameLen        = 256
	maxDescriptionLen = 2000
	maxTypeLen        = 64
	maxReasonLen      = 256
	maxCodeLen        = 64
)

// Ticket is a TMF621 trouble ticket. OrderID, ServiceOrderID, SagaID and CustomerID name the
// process it is about (opaque ids, may be empty): the references a consumer of
// evt.troubleticket.resolved uses to resume it.
type Ticket struct {
	ID          string
	Name        string
	Description string
	Severity    string
	TicketType  string
	Source      string
	// SourceKey identifies the event the ticket was opened for; empty for a manual ticket.
	SourceKey          string
	Status             string
	OrderID            string
	ServiceOrderID     string
	SagaID             string
	CustomerID         string
	StatusChangeReason string
	Resolution         string
	ResolutionCode     string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	ResolvedAt         *time.Time
	// ExpectedResolutionDate (TMF621) is the SLA due date, from the rule table when the ticket was
	// opened; nil for a ticket that predates the clock, which never breaches.
	ExpectedResolutionDate *time.Time
	// SLABreachedAt is when the monitor marked the ticket breached; nil until it did, then never
	// changed (the event is published once).
	SLABreachedAt *time.Time
}

// TicketRequest asks for a new ticket. The event constructors (FailedServiceOrder.Request,
// HeldOrder.Request) fill Source and SourceKey; REST fills only the fields of a manual ticket.
type TicketRequest struct {
	Name           string
	Description    string
	Severity       string
	TicketType     string
	Source         string
	SourceKey      string
	OrderID        string
	ServiceOrderID string
	SagaID         string
	CustomerID     string
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidRequest, fmt.Sprintf(format, args...))
}

func tooLong(s string, n int) bool { return utf8.RuneCountInString(s) > n }

// truncate cuts s to at most n runes.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Validate refuses a request that can never be processed.
func (r TicketRequest) Validate() error {
	if strings.TrimSpace(r.Name) == "" || tooLong(r.Name, maxNameLen) {
		return invalid("name is required, at most %d characters", maxNameLen)
	}
	switch {
	case tooLong(r.Description, maxDescriptionLen):
		return invalid("description is at most %d characters", maxDescriptionLen)
	case r.Severity != SeverityMinor && r.Severity != SeverityMajor && r.Severity != SeverityCritical:
		return invalid("severity must be minor, major or critical")
	case r.TicketType == "" || tooLong(r.TicketType, maxTypeLen):
		return invalid("ticketType is required, at most %d characters", maxTypeLen)
	}
	for name, v := range map[string]string{"orderId": r.OrderID, "serviceOrderId": r.ServiceOrderID, "sagaId": r.SagaID, "customerId": r.CustomerID} {
		if tooLong(v, maxIDLen) {
			return invalid("%s is at most %d characters", name, maxIDLen)
		}
	}
	return nil
}

// stamp is a time as the database keeps it (UTC, microseconds), so the ticket a request answers
// with and the events it records read the same as the ticket read back later.
func stamp(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// NewTicket builds the acknowledged ticket of a validated request.
func NewTicket(r TicketRequest, now time.Time) Ticket {
	return Ticket{
		ID: uuid.NewString(), Name: r.Name, Description: r.Description, Severity: r.Severity, TicketType: r.TicketType,
		Source: r.Source, SourceKey: r.SourceKey, Status: StatusAcknowledged,
		OrderID: r.OrderID, ServiceOrderID: r.ServiceOrderID, SagaID: r.SagaID, CustomerID: r.CustomerID,
		CreatedAt: stamp(now), UpdatedAt: stamp(now),
	}
}

// StartClock sets the ticket's due date from the rule table: its creation plus the duration of
// its severity and type. A ticket no rule covers gets no clock.
func (t *Ticket) StartClock(rules SLARules) {
	if d, ok := rules.Duration(t.Severity, t.TicketType); ok {
		due := stamp(t.CreatedAt.Add(d))
		t.ExpectedResolutionDate = &due
	}
}

// MarkBreached marks the ticket breached at now and reports whether it did: only a ticket that is
// still open (acknowledged or inProgress; a resolved, closed or cancelled ticket never breaches),
// has a due date that is before now, and was not marked before.
func (t *Ticket) MarkBreached(now time.Time) bool {
	open := t.Status == StatusAcknowledged || t.Status == StatusInProgress
	if !open || t.ExpectedResolutionDate == nil || t.SLABreachedAt != nil || !t.ExpectedResolutionDate.Before(now) {
		return false
	}
	at := stamp(now)
	t.SLABreachedAt = &at
	return true
}

// FailedServiceOrder is the part of evt.service.order.state.changed (state failed) that opens a
// ticket: the service order, the product order it fulfils (its externalId) and why it failed.
type FailedServiceOrder struct {
	ID         string
	ExternalID string
	OrderID    string
	SagaID     string
	CustomerID string
	Reason     string
}

// Request is the major fulfilment fallout ticket of the failed service order. The product order
// is the event's orderId, else its externalId (the product order id by contract).
func (f FailedServiceOrder) Request() (TicketRequest, error) {
	orderID := f.OrderID
	if orderID == "" {
		orderID = f.ExternalID
	}
	if f.ID == "" || tooLong(f.ID, maxIDLen) {
		return TicketRequest{}, invalid("serviceOrder.id is required, at most %d characters", maxIDLen)
	}
	r := TicketRequest{
		Name:           truncate("Fulfilment fallout: service order "+f.ID+" failed", maxNameLen),
		Description:    truncate(fmt.Sprintf("Service order %s of product order %s failed: %s", f.ID, orderID, f.Reason), maxDescriptionLen),
		Severity:       SeverityMajor,
		TicketType:     TypeFulfilmentFallout,
		Source:         SourceServiceOrderFailed,
		SourceKey:      "serviceOrder:" + f.ID,
		OrderID:        orderID,
		ServiceOrderID: f.ID,
		SagaID:         f.SagaID,
		CustomerID:     f.CustomerID,
	}
	return r, r.Validate()
}

// CompensationAlert is the part of evt.service.order.jeopardy.alert.created (a TMF641
// ServiceOrderJeopardyAlert of type compensationFailed) that opens a ticket: the compensation's
// id (the alert id, Service Ordering's externalId of the deactivation), the service order and
// item, and the activation whose configuration stays on the network.
type CompensationAlert struct {
	ID                   string
	Exception            string
	Message              string
	ServiceOrderID       string
	ServiceOrderItemID   string
	ActivationExternalID string
}

// Request is the major ticket of the configuration left on the network, once per compensation (the
// alert id), so a redelivered or repeated alert opens no second one. It names the service order,
// item and activation externalId so an operator can find the configuration.
func (a CompensationAlert) Request() (TicketRequest, error) {
	for name, v := range map[string]string{"id": a.ID, "serviceOrder.id": a.ServiceOrderID} {
		if v == "" || tooLong(v, maxIDLen) {
			return TicketRequest{}, invalid("serviceOrderJeopardyAlert.%s is required, at most %d characters", name, maxIDLen)
		}
	}
	r := TicketRequest{
		Name: truncate("Configuration left on the network: service order "+a.ServiceOrderID+" item "+a.ServiceOrderItemID, maxNameLen),
		Description: truncate(fmt.Sprintf("The compensating deactivation %s of activation %s (service order %s, item %s) ended as %s: %s",
			a.ID, a.ActivationExternalID, a.ServiceOrderID, a.ServiceOrderItemID, a.Exception, a.Message), maxDescriptionLen),
		Severity:       SeverityMajor,
		TicketType:     TypeCompensationFailed,
		Source:         SourceCompensationAlert,
		SourceKey:      "compensation:" + a.ID,
		ServiceOrderID: a.ServiceOrderID,
	}
	return r, r.Validate()
}

// HeldOrder is evt.order.management.held: an order held for the credit review.
type HeldOrder struct {
	OrderID    string
	SagaID     string
	CustomerID string
	Reasons    []string
}

// Request is the minor credit review ticket of the held order, once per order.
func (h HeldOrder) Request() (TicketRequest, error) {
	if h.OrderID == "" || tooLong(h.OrderID, maxIDLen) {
		return TicketRequest{}, invalid("orderId is required, at most %d characters", maxIDLen)
	}
	reasons := "no reason given"
	if len(h.Reasons) > 0 {
		reasons = strings.Join(h.Reasons, ", ")
	}
	r := TicketRequest{
		Name:        truncate("Credit review: order "+h.OrderID+" is held", maxNameLen),
		Description: truncate(fmt.Sprintf("Order %s is held for the credit review: %s", h.OrderID, reasons), maxDescriptionLen),
		Severity:    SeverityMinor,
		TicketType:  TypeCreditReview,
		Source:      SourceOrderHeld,
		SourceKey:   "order:" + h.OrderID + ":held",
		OrderID:     h.OrderID,
		SagaID:      h.SagaID,
		CustomerID:  h.CustomerID,
	}
	return r, r.Validate()
}

// Transition moves the ticket to the status to. It returns false and changes nothing when the
// ticket is in that status already (so a repeated request is idempotent) and ErrInvalidTransition
// when the machine does not allow it. A credit review ticket (source orderHeld) resolved with a
// resolutionCode other than approved or rejected is ErrInvalidRequest and stays as it was: that
// code is the decision Order Management applies, so a typo would leave the order held with nobody
// told. A resolved ticket records its resolution and code and the resolution date; any other move
// records reason as the status change reason.
func (t *Ticket) Transition(to string, req TransitionRequest, now time.Time) (changed bool, err error) {
	if t.Status == to {
		return false, nil
	}
	if !CanTransition(t.Status, to) {
		return false, fmt.Errorf("%w: %s to %s", ErrInvalidTransition, t.Status, to)
	}
	if to == StatusResolved && t.Source == SourceOrderHeld && req.ResolutionCode != ResolutionApproved && req.ResolutionCode != ResolutionRejected {
		return false, invalid("resolutionCode %q is not a review decision: a credit review ticket (source orderHeld) is resolved with %q or %q, exactly as written, because that decides the held order", req.ResolutionCode, ResolutionApproved, ResolutionRejected)
	}
	at := stamp(now)
	t.Status, t.UpdatedAt, t.StatusChangeReason = to, at, req.Reason
	if to == StatusResolved {
		t.Resolution, t.ResolutionCode, t.ResolvedAt = req.Resolution, req.ResolutionCode, &at
	}
	return true, nil
}

// TransitionRequest asks for a status change of a ticket.
type TransitionRequest struct {
	ID             string
	To             string
	Reason         string
	Resolution     string
	ResolutionCode string
}

// Validate refuses a request for a status that is not a target of the machine, a resolution
// without its text, or text that is too long.
func (r TransitionRequest) Validate() error {
	switch {
	case !IsCanonicalUUID(r.ID):
		return invalid("the ticket id must be a canonical UUID")
	case r.To != StatusInProgress && r.To != StatusResolved && r.To != StatusClosed && r.To != StatusCancelled:
		return invalid("status %q is not one a ticket can be moved to (inProgress, resolved, closed or cancelled)", r.To)
	case r.To == StatusResolved && strings.TrimSpace(r.Resolution) == "":
		return invalid("a resolved ticket needs a resolution")
	case tooLong(r.Reason, maxReasonLen):
		return invalid("statusChangeReason is at most %d characters", maxReasonLen)
	case tooLong(r.Resolution, maxDescriptionLen):
		return invalid("resolution is at most %d characters", maxDescriptionLen)
	case tooLong(r.ResolutionCode, maxCodeLen):
		return invalid("resolutionCode is at most %d characters", maxCodeLen)
	}
	return nil
}

// IsCanonicalUUID reports whether s is a UUID in its canonical form: 36 characters, lower-case
// hex with hyphens. uuid.Parse alone also accepts 32-hex, braced, urn:uuid and upper-case forms.
func IsCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// TicketFilter selects the tickets of a listing; empty fields select everything.
type TicketFilter struct {
	Status         string
	Source         string
	OrderID        string
	ServiceOrderID string
	CustomerID     string
	Offset         int
	Limit          int
}
