package handler

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"
)

// CatalogHandler consumes the service catalog's specification events into the replica.
type CatalogHandler struct{ uc ports.CatalogSyncUseCase }

// NewCatalogHandler wires the handler to its use case.
func NewCatalogHandler(uc ports.CatalogSyncUseCase) *CatalogHandler { return &CatalogHandler{uc: uc} }

// HandleSpecificationChanged handles evt.service.specification.created and .updated, which carry
// {"serviceSpecification": {...}} (services/service-catalog docs, section 6). A payload that is not
// JSON, or a specification that cannot be stored, is dead-lettered; a database failure is retried.
func (h *CatalogHandler) HandleSpecificationChanged(ctx context.Context, payload []byte) error {
	var evt struct {
		Specification domain.SpecDocument `json:"serviceSpecification"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	spec, err := evt.Specification.ToSpec()
	if err != nil {
		return rabbitmq.Permanent(err)
	}
	return h.uc.SpecificationChanged(ctx, spec)
}

// HandleSpecificationDeleted handles evt.service.specification.deleted: {"id", "deletedAt"}. The
// delete is ordered by the catalog's own deletedAt, so an event without one has no safe order and
// is dead-lettered instead of being stamped with the receipt time.
func (h *CatalogHandler) HandleSpecificationDeleted(ctx context.Context, payload []byte) error {
	var evt struct {
		ID        string    `json:"id"`
		DeletedAt time.Time `json:"deletedAt"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return rabbitmq.Permanent(err)
	}
	if evt.ID == "" || evt.DeletedAt.IsZero() {
		return rabbitmq.Permanent(errors.New("service specification delete event needs an id and a deletedAt"))
	}
	return h.uc.SpecificationDeleted(ctx, evt.ID, evt.DeletedAt.UTC())
}
