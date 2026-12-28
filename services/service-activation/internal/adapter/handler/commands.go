// Package handler is the northbound adapters: the handler of the command the service consumes and
// the read API (TMF640 monitor, TMF653 service test).
package handler

import (
	"context"
	"encoding/json"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
)

// Events handles the command from the broker.
type Events struct{ uc ports.Activation }

// NewEvents returns the command handler over uc.
func NewEvents(uc ports.Activation) *Events { return &Events{uc: uc} }

// commandBody is cmd.service.activation.create (docs/interfaces/service-activation.json).
type commandBody struct {
	ExternalID           string `json:"externalId"`
	ServiceOrderID       string `json:"serviceOrderId"`
	ItemID               string `json:"itemId"`
	SagaID               string `json:"sagaId"`
	ServiceSpecification struct {
		ID           string `json:"id"`
		ReferredType string `json:"@referredType"`
	} `json:"serviceSpecification"`
	ServiceCharacteristic []domain.Characteristic `json:"serviceCharacteristic"`
}

// HandleCreate handles cmd.service.activation.create. A command that can never be processed (not
// JSON, invalid) is dead-lettered (rabbitmq.Permanent); any other failure, the network not
// answering included, is returned so the command is redelivered with the consumer's backoff.
func (h *Events) HandleCreate(ctx context.Context, payload []byte) error {
	var b commandBody
	if err := json.Unmarshal(payload, &b); err != nil {
		return rabbitmq.Permanent(err)
	}
	_, err := h.uc.Activate(ctx, domain.ActivationRequest{
		ExternalID: b.ExternalID, ServiceOrderID: b.ServiceOrderID, ItemID: b.ItemID, SagaID: b.SagaID,
		SpecificationID: b.ServiceSpecification.ID, SpecificationType: b.ServiceSpecification.ReferredType,
		Characteristics: b.ServiceCharacteristic,
	})
	if errors.Is(err, domain.ErrInvalid) {
		return rabbitmq.Permanent(err)
	}
	return err
}

// deactivationBody is cmd.service.deactivation.create (docs/interfaces/service-activation.json).
type deactivationBody struct {
	ExternalID           string `json:"externalId"`
	ServiceOrderID       string `json:"serviceOrderId"`
	ItemID               string `json:"itemId"`
	SagaID               string `json:"sagaId"`
	ActivationExternalID string `json:"activationExternalId"`
	ServiceSpecification struct {
		ID string `json:"id"`
	} `json:"serviceSpecification"`
}

// HandleDeactivate handles cmd.service.deactivation.create, classifying failures like HandleCreate.
func (h *Events) HandleDeactivate(ctx context.Context, payload []byte) error {
	var b deactivationBody
	if err := json.Unmarshal(payload, &b); err != nil {
		return rabbitmq.Permanent(err)
	}
	_, err := h.uc.Deactivate(ctx, domain.DeactivationRequest{
		ExternalID: b.ExternalID, ServiceOrderID: b.ServiceOrderID, ItemID: b.ItemID, SagaID: b.SagaID,
		ActivationExternalID: b.ActivationExternalID, SpecificationID: b.ServiceSpecification.ID,
	})
	if errors.Is(err, domain.ErrInvalid) {
		return rabbitmq.Permanent(err)
	}
	return err
}
