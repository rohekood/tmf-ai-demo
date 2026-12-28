package domain

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// The command the service consumes to take a service down and the events it publishes about it, on
// ex.domain.service (docs/interfaces/service-activation.json).
const (
	CmdServiceDeactivationCreate    = "cmd.service.deactivation.create"
	EvtServiceDeactivationCompleted = "evt.service.deactivation.completed"
	EvtServiceDeactivationFailed    = "evt.service.deactivation.failed"
)

// DeactivationRequest is the command: take down the configuration an activation applied, for one RFS
// item of a service order of delete items.
type DeactivationRequest struct {
	// ExternalID is the idempotency key, <service order id>:<item id> of the delete order.
	ExternalID     string
	ServiceOrderID string
	ItemID         string
	SagaID         string
	// ActivationExternalID is the external id of the activation whose configuration is taken down.
	ActivationExternalID string
	SpecificationID      string
}

// Validate reports why the command can never be processed, as an ErrInvalid.
func (r DeactivationRequest) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"externalId", r.ExternalID}, {"serviceOrderId", r.ServiceOrderID}, {"itemId", r.ItemID},
		{"activationExternalId", r.ActivationExternalID}, {"serviceSpecification.id", r.SpecificationID},
	} {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("%w: %s is required", ErrInvalid, f.name)
		}
		if utf8.RuneCountInString(f.value) > maxIDLen {
			return fmt.Errorf("%w: %s is longer than %d characters", ErrInvalid, f.name, maxIDLen)
		}
	}
	return nil
}

// Deactivation is the stored take-down of one RFS item and its outcome. It is requested until the
// network took the configuration back (completed) or refused or could not find one to take back
// (failed).
type Deactivation struct {
	ID                   string
	ExternalID           string
	ServiceOrderID       string
	ItemID               string
	SagaID               string
	ActivationExternalID string
	SpecificationID      string
	State                string
	// Reason says why a failed deactivation failed (at most MaxReasonLen characters).
	Reason string
	// ConfigurationRef is the network's reference to the configuration that was taken down.
	ConfigurationRef string
	CreatedAt        time.Time
	CompletedAt      *time.Time
	UpdatedAt        time.Time
}

// NewDeactivation returns the requested deactivation of the command.
func NewDeactivation(id string, r DeactivationRequest, now time.Time) Deactivation {
	return Deactivation{
		ID: id, ExternalID: r.ExternalID, ServiceOrderID: r.ServiceOrderID, ItemID: r.ItemID, SagaID: r.SagaID,
		ActivationExternalID: r.ActivationExternalID, SpecificationID: r.SpecificationID,
		State: StateRequested, CreatedAt: now, UpdatedAt: now,
	}
}

// Final reports whether the deactivation has its result.
func (d Deactivation) Final() bool { return d.State != StateRequested }

// Complete records that the configuration ref was taken down.
func (d *Deactivation) Complete(ref string, now time.Time) {
	d.State, d.ConfigurationRef = StateCompleted, ref
	d.CompletedAt, d.UpdatedAt = &now, now
}

// Fail records why the configuration could not be taken down.
func (d *Deactivation) Fail(reason string, now time.Time) {
	d.State, d.Reason = StateFailed, Truncate(reason, MaxReasonLen)
	d.CompletedAt, d.UpdatedAt = &now, now
}

// EventKey is the routing key of the result event of a final deactivation.
func (d Deactivation) EventKey() string {
	if d.State == StateCompleted {
		return EvtServiceDeactivationCompleted
	}
	return EvtServiceDeactivationFailed
}
