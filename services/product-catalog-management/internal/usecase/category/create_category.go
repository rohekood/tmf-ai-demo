package category

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

type CreateCategory struct {
	repo      ports.CategoryRepository
	publisher ports.EventPublisher
	tm        repository.TransactionManager
}

func NewCreateCategory(repo ports.CategoryRepository, publisher ports.EventPublisher, tm repository.TransactionManager) *CreateCategory {
	return &CreateCategory{
		repo:      repo,
		publisher: publisher,
		tm:        tm,
	}
}

func (uc *CreateCategory) Execute(ctx context.Context, input ports.CreateCategoryInput) (*domain.Category, error) {
	lifecycleStatus := input.LifecycleStatus
	if lifecycleStatus == "" {
		lifecycleStatus = "Draft"
	}

	category := &domain.Category{
		ID:              domain.NewID(input.ID),
		Name:            input.Name,
		Description:     input.Description,
		ParentID:        input.ParentID,
		IsRoot:          input.IsRoot,
		CatalogID:       input.CatalogID,
		ValidFor:        input.ValidFor,
		LastUpdate:      time.Now().UTC(),
		LifecycleStatus: lifecycleStatus,
	}

	if err := category.Validate(); err != nil {
		return nil, err
	}

	// Persist & Publish in Transaction
	if err := uc.tm.Run(ctx, func(ctx context.Context) error {
		if err := uc.repo.Create(ctx, category); err != nil {
			return err
		}
		if err := uc.publisher.PublishCategoryCreated(ctx, domain.CategoryCreatedEvent{Category: category}); err != nil {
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
	stored, getErr := uc.repo.Get(ctx, category.ID)
	if getErr != nil {
		slog.Warn("create committed but read-back failed, replying with the built entity", "id", category.ID, "error", getErr)
	} else if stored != nil {
		return stored, nil
	}
	return category, nil
}
