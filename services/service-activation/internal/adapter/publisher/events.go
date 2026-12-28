package publisher

import (
	"time"

	"tmf/services/service-activation/internal/core/domain"
)

// resultEvent is evt.service.activation.completed|failed (docs/interfaces/service-activation.json):
// opaque ids, the outcome and the test result; no characteristics.
type resultEvent struct {
	ServiceActivation resultPayload `json:"serviceActivation"`
}

type resultPayload struct {
	ID               string      `json:"id"`
	ExternalID       string      `json:"externalId"`
	ServiceOrderID   string      `json:"serviceOrderId"`
	ItemID           string      `json:"itemId"`
	SagaID           string      `json:"sagaId,omitempty"`
	State            string      `json:"state"`
	Reason           string      `json:"reason,omitempty"`
	ConfigurationRef string      `json:"configurationRef,omitempty"`
	RolledBack       bool        `json:"rolledBack,omitempty"`
	Test             *testResult `json:"serviceTest,omitempty"`
	StartDate        time.Time   `json:"startDate"`
	CompletionDate   *time.Time  `json:"completionDate,omitempty"`
}

type testResult struct {
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
}

func toResult(a domain.Activation) resultEvent {
	p := resultPayload{
		ID: a.ID, ExternalID: a.ExternalID, ServiceOrderID: a.ServiceOrderID, ItemID: a.ItemID, SagaID: a.SagaID,
		State: a.State, Reason: a.Reason, ConfigurationRef: a.ConfigurationRef, RolledBack: a.RolledBack,
		StartDate: a.CreatedAt, CompletionDate: a.CompletedAt,
	}
	if a.TestResult != "" {
		p.Test = &testResult{Result: a.TestResult, Detail: a.TestDetail}
	}
	return resultEvent{ServiceActivation: p}
}

// deactivationEvent is evt.service.deactivation.completed|failed (docs/interfaces/service-activation.json).
type deactivationEvent struct {
	ServiceDeactivation deactivationPayload `json:"serviceDeactivation"`
}

type deactivationPayload struct {
	ID                   string     `json:"id"`
	ExternalID           string     `json:"externalId"`
	ServiceOrderID       string     `json:"serviceOrderId"`
	ItemID               string     `json:"itemId"`
	SagaID               string     `json:"sagaId,omitempty"`
	ActivationExternalID string     `json:"activationExternalId"`
	State                string     `json:"state"`
	Reason               string     `json:"reason,omitempty"`
	ConfigurationRef     string     `json:"configurationRef,omitempty"`
	StartDate            time.Time  `json:"startDate"`
	CompletionDate       *time.Time `json:"completionDate,omitempty"`
}

func toDeactivationResult(d domain.Deactivation) deactivationEvent {
	return deactivationEvent{ServiceDeactivation: deactivationPayload{
		ID: d.ID, ExternalID: d.ExternalID, ServiceOrderID: d.ServiceOrderID, ItemID: d.ItemID, SagaID: d.SagaID,
		ActivationExternalID: d.ActivationExternalID, State: d.State, Reason: d.Reason, ConfigurationRef: d.ConfigurationRef,
		StartDate: d.CreatedAt, CompletionDate: d.CompletedAt,
	}}
}
