package offering

import (
	"context"
	"errors"
	"log/slog"
	"time"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/google/uuid"
)

type CreateProductOffering struct {
	repo      ports.ProductOfferingRepository
	specRepo  ports.ProductSpecificationRepository
	publisher ports.EventPublisher
	tm        repository.TransactionManager
}

func NewCreateProductOffering(
	repo ports.ProductOfferingRepository,
	specRepo ports.ProductSpecificationRepository,
	publisher ports.EventPublisher,
	tm repository.TransactionManager,
) *CreateProductOffering {
	return &CreateProductOffering{
		repo:      repo,
		specRepo:  specRepo,
		publisher: publisher,
		tm:        tm,
	}
}

func (uc *CreateProductOffering) Execute(ctx context.Context, input ports.CreateProductOfferingInput) (*domain.ProductOffering, error) {
	offering := &domain.ProductOffering{
		ID:                     domain.NewID(input.ID),
		Name:                   input.Name,
		Description:            input.Description,
		IsBundle:               input.IsBundle,
		IsSellable:             input.IsSellable,
		LifecycleStatus:        input.LifecycleStatus,
		ValidFor:               input.ValidFor,
		ProductSpecificationID: input.ProductSpecID,
		CategoryIDs:            input.CategoryIDs,
		ProductOfferingPrice:   input.Prices,
		Attachments:            input.Attachments,
	}

	for i := range offering.Attachments {
		if offering.Attachments[i].ID == "" {
			offering.Attachments[i].ID = uuid.New().String()
		}
	}

	if offering.LifecycleStatus == "" {
		offering.LifecycleStatus = domain.LifecycleStatusDraft
	}

	// Validate Offering (Price, Enums)
	if err := offering.Validate(); err != nil {
		return nil, err
	}

	// Cross-Entity Validation: Specification
	if offering.ProductSpecificationID != nil {
		spec, err := uc.specRepo.Get(ctx, *offering.ProductSpecificationID)
		if err != nil {
			return nil, err // Spec must exist
		}
		if spec.LifecycleStatus == domain.SpecLifecycleStatusRetired {
			return nil, domain.NewValidationError("cannot create an offering for a retired specification")
		}
	}

	if err := uc.tm.Run(ctx, func(ctx context.Context) error {
		// Stamped inside the transaction, like a delete's deletedAt (see the update use case).
		offering.LastUpdate = time.Now().UTC()
		if err := uc.repo.Create(ctx, offering); err != nil {
			return err
		}

		if err := uc.publisher.PublishProductOfferingCreated(ctx, domain.ProductOfferingCreatedEvent{ProductOffering: offering}); err != nil {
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
	stored, getErr := uc.repo.Get(ctx, offering.ID)
	if getErr != nil {
		slog.Warn("create committed but read-back failed, replying with the built entity", "id", offering.ID, "error", getErr)
	} else if stored != nil {
		return stored, nil
	}
	return offering, nil
}
