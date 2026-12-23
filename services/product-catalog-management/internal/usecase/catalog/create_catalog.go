package catalog

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

type CreateCatalog struct {
	repo      ports.CatalogRepository
	publisher ports.EventPublisher
	tm        repository.TransactionManager
}

func NewCreateCatalog(repo ports.CatalogRepository, publisher ports.EventPublisher, tm repository.TransactionManager) *CreateCatalog { // Added TM
	return &CreateCatalog{
		repo:      repo,
		publisher: publisher,
		tm:        tm, // Inject TM
	}
}

func (uc *CreateCatalog) Execute(ctx context.Context, input ports.CreateCatalogInput) (*domain.Catalog, error) {
	lifecycleStatus := input.LifecycleStatus
	if lifecycleStatus == "" {
		lifecycleStatus = "Draft"
	}

	// 1. Create Domain Entity
	catalog := &domain.Catalog{
		ID:              domain.NewID(input.ID),
		Name:            input.Name,
		Description:     input.Description,
		ValidFor:        input.ValidFor,
		LastUpdate:      time.Now().UTC(),
		LifecycleStatus: lifecycleStatus,
	}

	// 2. Validate
	if err := catalog.Validate(); err != nil {
		return nil, err
	}

	// 3. Persist & Publish in Transaction
	if err := uc.tm.Run(ctx, func(ctx context.Context) error {
		if err := uc.repo.Create(ctx, catalog); err != nil {
			return err
		}
		if err := uc.publisher.PublishCatalogCreated(ctx, domain.CatalogCreatedEvent{Catalog: catalog}); err != nil {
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
	stored, getErr := uc.repo.Get(ctx, catalog.ID)
	if getErr != nil {
		slog.Warn("create committed but read-back failed, replying with the built entity", "id", catalog.ID, "error", getErr)
	} else if stored != nil {
		return stored, nil
	}
	return catalog, nil
}
