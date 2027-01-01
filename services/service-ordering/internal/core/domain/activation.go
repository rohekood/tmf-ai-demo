package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// Routing keys of Service Activation (docs/interfaces/service-activation.json): the command this
// service sends on ex.domain.service (q.service.activation) and the two results it consumes from
// q.service.ordering.activation, bound on the same exchange.
const (
	CmdServiceActivationCreate    = "cmd.service.activation.create"
	EvtServiceActivationCompleted = "evt.service.activation.completed"
	EvtServiceActivationFailed    = "evt.service.activation.failed"

	// The deactivation of a terminated service: the command to Service Activation, and its two
	// results, consumed from the same queue as the activation results.
	CmdServiceDeactivationCreate    = "cmd.service.deactivation.create"
	EvtServiceDeactivationCompleted = "evt.service.deactivation.completed"
	EvtServiceDeactivationFailed    = "evt.service.deactivation.failed"

	// EvtServiceOrderJeopardyAlert announces that a compensating deactivation could not be done (a
	// TMF641 ServiceOrderJeopardyAlert), on ex.domain.service like the order's state event.
	EvtServiceOrderJeopardyAlert = "evt.service.order.jeopardy.alert.created"
)

// Activation request states. An activation is the configuration and post-activation test this
// service asked Service Activation for, for one resource facing service (RFS) item of a service
// order. It is requested until the result arrives, then completed (configured and the test
// passed) or failed (refused, or the test failed). cancelled means the service order failed, timed
// out or was cancelled first: a result that arrives later is ignored.
const (
	ActivationRequested = "requested"
	ActivationCompleted = "completed"
	ActivationFailed    = "failed"
	ActivationCancelled = "cancelled"
)

// maxActivationCharacteristicNameLen is the longest characteristic name Service Activation accepts
// (a longer one would dead-letter the whole command, so the order would wait for a result that
// never comes); an order item may carry names of up to 256 characters.
const maxActivationCharacteristicNameLen = 128

// Activation is the activation requested for one RFS item of a service order.
type Activation struct {
	// ExternalID is the idempotency key of the command: ResourceExternalID, the same shape as the
	// key of the item's resource order.
	ExternalID     string
	ServiceOrderID string
	ItemID         string
	SagaID         string
	// SpecificationID and SpecificationType are the item's service specification.
	SpecificationID   string
	SpecificationType string
	// Characteristics are the item's, sent with the command. They are only set on the plan (the
	// order keeps them), never read back from the table.
	Characteristics []Characteristic
	// TargetExternalID is set on a deactivation (the activation of a delete item): the ExternalID
	// of the activation it undoes. It is only set on the plan, never read back from the table.
	TargetExternalID string
	State            string
	// Reason is why the activation failed, as Service Activation stated it.
	Reason    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ActivationCharacteristics are the characteristics the command carries: those Service Activation
// can accept (a name of at most 128 characters).
func (a Activation) ActivationCharacteristics() []Characteristic {
	out := make([]Characteristic, 0, len(a.Characteristics))
	for _, c := range a.Characteristics {
		if len([]rune(c.Name)) <= maxActivationCharacteristicNameLen {
			out = append(out, c)
		}
	}
	return out
}

// isResourceFacing reports whether the item is a resource facing service: its specification says
// so, or it is one that needs resources (an item of an older sender without @referredType).
func isResourceFacing(it OrderItem) bool {
	if it.SpecificationType == typeResourceFacingSpec {
		return true
	}
	_, planned := resourcePlan[it.SpecificationID]
	return it.SpecificationType == "" && planned
}

// PlanActivations returns one activation per resource facing item of o, in item order.
func PlanActivations(o Order, now time.Time) []Activation {
	var out []Activation
	for _, it := range o.Items {
		if !isResourceFacing(it) {
			continue
		}
		out = append(out, Activation{
			ExternalID: ResourceExternalID(o.ID, it.ID), ServiceOrderID: o.ID, ItemID: it.ID, SagaID: o.SagaID,
			SpecificationID: it.SpecificationID, SpecificationType: it.SpecificationType,
			Characteristics: append([]Characteristic(nil), it.Characteristics...),
			State:           ActivationRequested, CreatedAt: stamp(now), UpdatedAt: stamp(now),
		})
	}
	return out
}

// PlanDeactivation returns the deactivation of the delete item it of the order o, which undoes the
// activation target of the service it terminates. It is stored in the activation table, keyed
// like an activation, so the result is applied the same way.
func PlanDeactivation(o Order, it OrderItem, target Activation, now time.Time) Activation {
	return Activation{
		ExternalID: ResourceExternalID(o.ID, it.ID), ServiceOrderID: o.ID, ItemID: it.ID, SagaID: o.SagaID,
		SpecificationID: it.SpecificationID, SpecificationType: it.SpecificationType,
		TargetExternalID: target.ExternalID,
		State:            ActivationRequested, CreatedAt: stamp(now), UpdatedAt: stamp(now),
	}
}

// compensationSuffix ends the externalId of a compensating deactivation (CompensationExternalID).
const compensationSuffix = ":undo"

// CompensationExternalID is the idempotency key of the deactivation that takes back an activation
// which completed after its service order gave up on it: the activation's key plus ":undo" (a
// digest of it when that would pass the 128 characters Service Activation accepts). Stable, so a
// redelivered late result asks for the same deactivation again and Service Activation answers it once.
func CompensationExternalID(activationExternalID string) string {
	if !tooLong(activationExternalID+compensationSuffix, maxResourceExternalIDLen) {
		return activationExternalID + compensationSuffix
	}
	sum := sha256.Sum256([]byte(activationExternalID))
	return hex.EncodeToString(sum[:]) + compensationSuffix
}

// PlanCompensation returns the deactivation that undoes act, an activation that completed after its
// service order failed, timed out or was cancelled, as the command is sent (and sent again by the
// retry), keyed by CompensationExternalID. What tracks it is the Compensation row (NewCompensation).
func PlanCompensation(act Activation, now time.Time) Activation {
	return Activation{
		ExternalID: CompensationExternalID(act.ExternalID), ServiceOrderID: act.ServiceOrderID, ItemID: act.ItemID, SagaID: act.SagaID,
		SpecificationID: act.SpecificationID, SpecificationType: act.SpecificationType,
		TargetExternalID: act.ExternalID,
		State:            ActivationRequested, CreatedAt: stamp(now), UpdatedAt: stamp(now),
	}
}

// ActivationResult is evt.service.activation.completed or .failed (or the deactivation's) as this
// service reads it.
type ActivationResult struct {
	ExternalID string
	// Deactivation is set on the result of a deactivation.
	Deactivation bool
	// State is ActivationCompleted or ActivationFailed.
	State  string
	Reason string
}

// Validate refuses a result that names no activation.
func (r ActivationResult) Validate() error {
	if r.ExternalID == "" || tooLong(r.ExternalID, maxResourceExternalIDLen) {
		return invalid("serviceActivation.externalId is required, at most %d characters", maxResourceExternalIDLen)
	}
	return nil
}

// FailureReason is the reason of a service order that failed because an activation did.
func (r ActivationResult) FailureReason() string {
	reason := "service activation failed"
	if r.Deactivation {
		reason = "service deactivation failed"
	}
	if r.Reason != "" {
		reason += ": " + strings.TrimSpace(r.Reason)
	}
	rs := []rune(reason)
	if len(rs) > maxReasonLen {
		rs = rs[:maxReasonLen]
	}
	return string(rs)
}

// Compensation states. A compensation is the record of one compensating deactivation this service
// queued: requested until Service Activation answers, then completed (the configuration is down),
// failed (Service Activation refused, the configuration stays on the network) or abandoned (no
// answer after the last attempt). failed and abandoned raise a jeopardy alert.
const (
	CompensationRequested = "requested"
	CompensationCompleted = "completed"
	CompensationFailed    = "failed"
	CompensationAbandoned = "abandoned"
)

// MaxCompensationAttempts bounds how many times the deactivation command is sent, the first send
// included; a compensation still unanswered after the last one (and one more fulfilment timeout)
// is abandoned and alerted.
const MaxCompensationAttempts = 5

// Compensation is the stored record of a compensating deactivation. Only an externalId found here
// is the result of a compensation: a foreign id that merely looks like one is not.
type Compensation struct {
	// ExternalID is the key of the deactivation command (CompensationExternalID).
	ExternalID string
	// ActivationExternalID is the activation whose configuration it takes down.
	ActivationExternalID string
	ServiceOrderID       string
	ItemID               string
	State                string
	// Attempts is how many times the command was sent.
	Attempts  int
	Reason    string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// NewCompensation returns the record of the first send of the compensation of act.
func NewCompensation(act Activation, now time.Time) Compensation {
	return Compensation{
		ExternalID: CompensationExternalID(act.ExternalID), ActivationExternalID: act.ExternalID,
		ServiceOrderID: act.ServiceOrderID, ItemID: act.ItemID,
		State: CompensationRequested, Attempts: 1, CreatedAt: stamp(now), UpdatedAt: stamp(now),
	}
}
