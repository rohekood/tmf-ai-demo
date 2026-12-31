package offering

import (
	"context"
	"fmt"
	"slices"
	"time"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/google/uuid"
)

type UpdateProductOfferingUseCase struct {
	repo      ports.ProductOfferingRepository
	specRepo  ports.ProductSpecificationRepository
	publisher ports.EventPublisher
	tm        repository.TransactionManager
}

func NewUpdateProductOfferingUseCase(
	repo ports.ProductOfferingRepository,
	specRepo ports.ProductSpecificationRepository,
	publisher ports.EventPublisher,
	tm repository.TransactionManager,
) ports.UpdateProductOfferingUseCase {
	return &UpdateProductOfferingUseCase{
		repo:      repo,
		specRepo:  specRepo,
		publisher: publisher,
		tm:        tm,
	}
}

func (uc *UpdateProductOfferingUseCase) Execute(ctx context.Context, input ports.UpdateProductOfferingInput) (*domain.ProductOffering, error) {
	offering, err := uc.repo.Get(ctx, input.ID)
	if err != nil {
		return nil, err
	}

	if input.Name != nil {
		offering.Name = *input.Name
	}
	if input.Description != nil {
		offering.Description = *input.Description
	}

	if input.LifecycleStatus != nil {
		newStatus := *input.LifecycleStatus
		// Validate Transitions
		if err := validateLifecycleTransition(offering.LifecycleStatus, newStatus); err != nil {
			return nil, err
		}

		// Cross-Entity Validation on Activation
		if newStatus == domain.LifecycleStatusActive {
			var specID string
			if offering.ProductSpecificationID != nil {
				specID = *offering.ProductSpecificationID
			}

			if specID != "" {
				spec, err := uc.specRepo.Get(ctx, specID)
				if err != nil {
					return nil, err
				}
				if spec.LifecycleStatus == domain.SpecLifecycleStatusRetired {
					return nil, domain.NewValidationError("cannot activate an offering whose specification is retired")
				}
			}
		}
		offering.LifecycleStatus = newStatus
	}

	if input.ValidFor != nil {
		offering.ValidFor = *input.ValidFor
	}
	if input.IsBundle != nil {
		offering.IsBundle = *input.IsBundle
	}
	if input.IsSellable != nil {
		offering.IsSellable = *input.IsSellable
	}
	if input.CategoryIDs != nil {
		offering.CategoryIDs = input.CategoryIDs
	}
	if input.Prices != nil {
		offering.ProductOfferingPrice = input.Prices
	}
	// The stored attachments, to tell an echoed attachment from a new or changed one.
	storedAttachments := slices.Clone(offering.Attachments)
	if input.Attachments != nil {
		offering.Attachments = input.Attachments
		for i := range offering.Attachments {
			if offering.Attachments[i].ID == "" {
				offering.Attachments[i].ID = uuid.New().String()
			}
		}
	}

	// The fee currency is validated only when the request replaces the prices, so a stored
	// mismatched offering can still be renamed or retired. Attachments likewise, and then only
	// the new or changed ones: an attachment stored before url validation existed must not block an
	// unrelated update (e.g. a rename) or a request that echoes it back unchanged.
	if err := offering.ValidateFields(); err != nil {
		return nil, err
	}
	if input.Prices != nil {
		if err := offering.ValidateFeeCurrency(); err != nil {
			return nil, err
		}
	}
	if input.Attachments != nil {
		if err := offering.ValidateChangedAttachments(storedAttachments); err != nil {
			return nil, err
		}
	}

	if err := uc.tm.Run(ctx, func(ctx context.Context) error {
		// Stamped inside the transaction, like a delete's deletedAt, so lastUpdate is never
		// older than a delete that committed while this update was being prepared.
		offering.LastUpdate = time.Now().UTC()
		if err := uc.repo.Update(ctx, offering); err != nil {
			return err
		}

		if err := uc.publisher.PublishProductOfferingUpdated(ctx, domain.ProductOfferingUpdatedEvent{ProductOffering: offering}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return offering, nil
}

func validateLifecycleTransition(oldStatus, newStatus string) error {
	if oldStatus == newStatus {
		return nil
	}
	// Simplified State Machine
	switch oldStatus {
	case domain.LifecycleStatusDraft:
		if newStatus == domain.LifecycleStatusActive || newStatus == domain.LifecycleStatusRetired {
			return nil
		}
	case domain.LifecycleStatusActive:
		if newStatus == domain.LifecycleStatusSuspended || newStatus == domain.LifecycleStatusRetired {
			return nil
		}
	case domain.LifecycleStatusSuspended:
		if newStatus == domain.LifecycleStatusActive || newStatus == domain.LifecycleStatusRetired {
			return nil
		}
	case domain.LifecycleStatusRetired:
		// No exit from retired usually, maybe allowed for correction? Sticking to strict for now.
		return domain.NewValidationError("lifecycleStatus cannot change from Retired")
	}
	// Allow transition if old status was unknown or empty (migration case)
	if oldStatus == "" {
		return nil
	}

	// Default: Allow for now if not strictly forbidden above?
	// Or stricter: return error. Let's return error to be safe.
	return domain.NewValidationError(fmt.Sprintf("lifecycleStatus cannot change from %s to %s", quoteStatus(oldStatus), quoteStatus(newStatus)))
}

// maxStatusEcho bounds how much of a caller-supplied status string is echoed back
// in a validation detail.
const maxStatusEcho = 32

// quoteStatus renders a caller-supplied status for an error message: truncated to
// maxStatusEcho runes (with "..." when cut) and %q-quoted so control characters
// are escaped.
func quoteStatus(status string) string {
	if r := []rune(status); len(r) > maxStatusEcho {
		status = string(r[:maxStatusEcho]) + "..."
	}
	return fmt.Sprintf("%q", status)
}
