package specification

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

type CreateProductSpecification struct {
	repo      ports.ProductSpecificationRepository
	publisher ports.EventPublisher
	tm        repository.TransactionManager
}

func NewCreateProductSpecification(repo ports.ProductSpecificationRepository, publisher ports.EventPublisher, tm repository.TransactionManager) *CreateProductSpecification {
	return &CreateProductSpecification{
		repo:      repo,
		publisher: publisher,
		tm:        tm,
	}
}

func (uc *CreateProductSpecification) Execute(ctx context.Context, input ports.CreateProductSpecificationInput) (*domain.ProductSpecification, error) {
	spec := &domain.ProductSpecification{
		ID:              domain.NewID(input.ID),
		Name:            input.Name,
		ProductNumber:   input.ProductNumber,
		Description:     input.Description,
		IsBundle:        input.IsBundle,
		LifecycleStatus: input.LifecycleStatus,
		ValidFor:        input.ValidFor,
		Characteristics: input.Characteristics,
		LastUpdate:      time.Now().UTC(),
	}

	if spec.LifecycleStatus == "" {
		spec.LifecycleStatus = "Created"
	}

	if err := spec.Validate(); err != nil {
		return nil, err
	}

	// Persist & Publish in Transaction
	if err := uc.tm.Run(ctx, func(ctx context.Context) error {
		if err := uc.repo.Create(ctx, spec); err != nil {
			return err
		}
		if err := uc.publisher.PublishProductSpecificationCreated(ctx, domain.ProductSpecificationCreatedEvent{ProductSpecification: spec}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		if errors.Is(err, domain.ErrAlreadyExists) && input.ID != "" {
			// Redelivery of a create that already committed: reply with the stored row. When the
			// read-back fails keep the original conflict, not the secondary error.
			if stored, getErr := uc.repo.Get(ctx, input.ID); getErr == nil {
				return stored, nil
			}
		}
		return nil, err
	}

	// Reply with the row as stored, the same shape a redelivery's reply has (Postgres truncates
	// timestamps to microseconds and returns them in UTC). The create has committed, so a failed
	// read-back falls back to the entity that was built.
	stored, getErr := uc.repo.Get(ctx, spec.ID)
	if getErr != nil {
		slog.Warn("create committed but read-back failed, replying with the built entity", "id", spec.ID, "error", getErr)
	} else if stored != nil {
		return stored, nil
	}
	return spec, nil
}
