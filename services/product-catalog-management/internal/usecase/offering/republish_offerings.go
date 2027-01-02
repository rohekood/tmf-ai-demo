package offering

import (
	"context"
	"errors"
	"fmt"
	"time"

	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

// RepublishProductOfferingsUseCase re-emits evt.catalog.offering.updated for the stored offerings.
// A replica keeps a row only when the event is newer than the one it holds, so each offering is
// stamped with a fresh lastUpdate, exactly as an update that changes nothing would. The stored
// data is not validated again (an offering that was valid when it was saved must still reach the
// replicas). Each offering is its own transaction: a failure stops the run, the offerings done
// before it stay republished, and running it again is harmless (replicas apply the latest event).
type RepublishProductOfferingsUseCase struct {
	repo      ports.ProductOfferingRepository
	publisher ports.EventPublisher
	tm        repository.TransactionManager
}

func NewRepublishProductOfferingsUseCase(
	repo ports.ProductOfferingRepository,
	publisher ports.EventPublisher,
	tm repository.TransactionManager,
) ports.RepublishProductOfferingsUseCase {
	return &RepublishProductOfferingsUseCase{repo: repo, publisher: publisher, tm: tm}
}

func (uc *RepublishProductOfferingsUseCase) Execute(ctx context.Context, input ports.RepublishProductOfferingsInput) (ports.RepublishProductOfferingsResult, error) {
	var result ports.RepublishProductOfferingsResult
	stored, err := uc.repo.List(ctx, nil)
	if err != nil {
		return result, err
	}
	for _, listed := range stored {
		if input.UsagePricesOnly && !hasUsagePrice(listed) {
			continue
		}
		err := uc.tm.Run(ctx, func(ctx context.Context) error {
			// Read again inside the transaction, with the row locked: the list may be stale by now,
			// and the whole row is written back, so a change committed between an unlocked read
			// and that write would be reverted (and the replicas would get the stale body under a
			// newer lastUpdate). A concurrent writer waits for this transaction instead.
			current, err := uc.repo.GetForUpdate(ctx, listed.ID)
			if err != nil {
				return err
			}
			current.LastUpdate = time.Now().UTC()
			if err := uc.repo.Update(ctx, current); err != nil {
				return err
			}
			return uc.publisher.PublishProductOfferingUpdated(ctx, domain.ProductOfferingUpdatedEvent{ProductOffering: current})
		})
		if errors.Is(err, domain.ErrNotFound) {
			continue // deleted since it was listed: nothing to republish
		}
		if err != nil {
			return result, fmt.Errorf("republish offering %s after %d done: %w", listed.ID, result.Republished, err)
		}
		result.Republished++
	}
	return result, nil
}

func hasUsagePrice(o *domain.ProductOffering) bool {
	for _, p := range o.ProductOfferingPrice {
		if p.PriceType == "usage" {
			return true
		}
	}
	return false
}
