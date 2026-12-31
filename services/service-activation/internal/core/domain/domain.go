// Package domain holds the service activation model: the command to activate one RFS item, the
// activation with the outcome of the network configuration and of the post-activation test, and
// the rules between them. It has no dependency on the outside world.
package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// The command the service consumes and the events it publishes, on ex.domain.service
// (docs/interfaces/service-activation.json).
const (
	CmdServiceActivationCreate    = "cmd.service.activation.create"
	EvtServiceActivationCompleted = "evt.service.activation.completed"
	EvtServiceActivationFailed    = "evt.service.activation.failed"
)

// Activation states: requested until the network configuration and the post-activation test are
// both done, then completed (configured and the test passed) or failed.
const (
	StateRequested = "requested"
	StateCompleted = "completed"
	StateFailed    = "failed"
)

// Test results of the post-activation service test; empty until it ran.
const (
	TestPassed = "passed"
	TestFailed = "failed"
)

// Limits of the command, matching the columns and the reason of a failed service order.
const (
	maxIDLen             = 128
	maxCharacteristics   = 50
	maxCharacteristicLen = 128
	maxValueLen          = 1024
	// MaxReasonLen is the longest failure reason (Service Ordering stores at most 256 characters).
	MaxReasonLen = 256
	// MaxDetailLen is the longest test detail kept.
	MaxDetailLen = 512
)

var (
	// ErrInvalid wraps a command that can never be processed: it is dead-lettered, not retried.
	ErrInvalid = errors.New("invalid activation request")
	// ErrNotFound is returned for an activation that does not exist.
	ErrNotFound = errors.New("activation not found")
	// ErrRejected is what a network adapter returns when the network refuses the configuration or
	// the test cannot pass: a definite answer, recorded as a failed activation. Any other adapter
	// error is transient (the network could not be asked) and the command is retried.
	ErrRejected = errors.New("rejected by the network")
)

// Characteristic is one configuration value of the service (the s.5.2 matrix of the decomposition).
type Characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ActivationRequest is the command: activate one RFS item of a service order.
type ActivationRequest struct {
	// ExternalID is the idempotency key, <service order id>:<item id>.
	ExternalID     string
	ServiceOrderID string
	ItemID         string
	SagaID         string
	// SpecificationID and SpecificationType name the service specification of the item.
	SpecificationID   string
	SpecificationType string
	Characteristics   []Characteristic
}

// Validate reports why the command can never be processed, as an ErrInvalid.
func (r ActivationRequest) Validate() error {
	for _, f := range []struct{ name, value string }{
		{"externalId", r.ExternalID}, {"serviceOrderId", r.ServiceOrderID}, {"itemId", r.ItemID},
		{"serviceSpecification.id", r.SpecificationID},
	} {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("%w: %s is required", ErrInvalid, f.name)
		}
		if utf8.RuneCountInString(f.value) > maxIDLen {
			return fmt.Errorf("%w: %s is longer than %d characters", ErrInvalid, f.name, maxIDLen)
		}
	}
	if len(r.Characteristics) > maxCharacteristics {
		return fmt.Errorf("%w: more than %d characteristics", ErrInvalid, maxCharacteristics)
	}
	for _, c := range r.Characteristics {
		if strings.TrimSpace(c.Name) == "" || utf8.RuneCountInString(c.Name) > maxCharacteristicLen {
			return fmt.Errorf("%w: a characteristic name must be 1-%d characters", ErrInvalid, maxCharacteristicLen)
		}
		if utf8.RuneCountInString(c.Value) > maxValueLen {
			return fmt.Errorf("%w: characteristic %q is longer than %d characters", ErrInvalid, c.Name, maxValueLen)
		}
	}
	return nil
}

// Activation is the stored activation of one RFS item and its outcome.
type Activation struct {
	ID                string
	ExternalID        string
	ServiceOrderID    string
	ItemID            string
	SagaID            string
	SpecificationID   string
	SpecificationType string
	Characteristics   []Characteristic
	State             string
	// Reason says why a failed activation failed (at most MaxReasonLen characters).
	Reason string
	// ConfigurationRef is the network's reference to the configuration it applied.
	ConfigurationRef string
	// TestResult and TestDetail are the post-activation service test's outcome.
	TestResult string
	TestDetail string
	// RolledBack is true when the configuration was taken back after a failed test.
	RolledBack  bool
	CreatedAt   time.Time
	CompletedAt *time.Time
	UpdatedAt   time.Time
}

// New returns the requested activation of the command.
func New(id string, r ActivationRequest, now time.Time) Activation {
	return Activation{
		ID: id, ExternalID: r.ExternalID, ServiceOrderID: r.ServiceOrderID, ItemID: r.ItemID, SagaID: r.SagaID,
		SpecificationID: r.SpecificationID, SpecificationType: r.SpecificationType, Characteristics: r.Characteristics,
		State: StateRequested, CreatedAt: now, UpdatedAt: now,
	}
}

// Request returns the command the activation was made from.
func (a Activation) Request() ActivationRequest {
	return ActivationRequest{
		ExternalID: a.ExternalID, ServiceOrderID: a.ServiceOrderID, ItemID: a.ItemID, SagaID: a.SagaID,
		SpecificationID: a.SpecificationID, SpecificationType: a.SpecificationType, Characteristics: a.Characteristics,
	}
}

// Final reports whether the activation has its result.
func (a Activation) Final() bool { return a.State != StateRequested }

// Complete records a passed test: the activation is completed.
func (a *Activation) Complete(ref, detail string, now time.Time) {
	a.State, a.ConfigurationRef, a.TestResult, a.TestDetail = StateCompleted, ref, TestPassed, Truncate(detail, MaxDetailLen)
	a.finish(now)
}

// FailRejected records that the network refused the configuration: nothing was applied.
func (a *Activation) FailRejected(detail string, now time.Time) {
	a.State, a.Reason = StateFailed, Truncate("activation rejected by the network: "+detail, MaxReasonLen)
	a.finish(now)
}

// FailTest records a failed post-activation test of the configuration ref; rolledBack says whether
// the configuration was taken back.
func (a *Activation) FailTest(ref, detail string, rolledBack bool, now time.Time) {
	a.State, a.ConfigurationRef, a.TestResult, a.TestDetail = StateFailed, ref, TestFailed, Truncate(detail, MaxDetailLen)
	a.Reason, a.RolledBack = Truncate("post-activation test failed: "+detail, MaxReasonLen), rolledBack
	a.finish(now)
}

// FailUnavailable records that the network could not be asked for longer than the retry budget:
// the command is given up on. ref is the configuration that was applied before the test could not
// run, empty when the configuration itself could not be applied; rolledBack says whether it was
// taken back.
func (a *Activation) FailUnavailable(ref, detail string, rolledBack bool, now time.Time) {
	a.State, a.ConfigurationRef, a.RolledBack = StateFailed, ref, rolledBack
	a.Reason = Truncate("network unavailable, gave up retrying: "+detail, MaxReasonLen)
	a.finish(now)
}

func (a *Activation) finish(now time.Time) {
	a.CompletedAt, a.UpdatedAt = &now, now
}

// EventKey is the routing key of the result event of a final activation.
func (a Activation) EventKey() string {
	if a.State == StateCompleted {
		return EvtServiceActivationCompleted
	}
	return EvtServiceActivationFailed
}

// Truncate cuts s to at most n characters.
func Truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Filter selects activations in a list; empty fields match everything.
type Filter struct {
	ServiceOrderID string
	State          string
}

// ValidState reports whether s is an activation state.
func ValidState(s string) bool {
	return s == StateRequested || s == StateCompleted || s == StateFailed
}
