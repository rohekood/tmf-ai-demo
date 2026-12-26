// Package usecase implements the Resource Inventory use cases.
package usecase

import (
	"context"
	"time"

	"github.com/google/uuid"

	"tmf/services/resource-inventory/internal/core/domain"
	"tmf/services/resource-inventory/internal/core/ports"
)

type resourceUseCase struct {
	repo ports.Repository
	now  func() time.Time
}

// NewResourceUseCase returns the resource use case over its repository.
func NewResourceUseCase(repo ports.Repository) ports.ResourceUseCase {
	return &resourceUseCase{repo: repo, now: time.Now}
}

func (u *resourceUseCase) ResourceOrderCompleted(ctx context.Context, evt domain.ResourceOrderEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	resources, err := domain.ResourcesOf(evt, domain.StateReserved, u.now())
	if err != nil {
		return err
	}
	return u.repo.CreateResources(ctx, resources)
}

func (u *resourceUseCase) ResourceOrderCancelled(ctx context.Context, evt domain.ResourceOrderEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	at := u.now()
	retired, err := domain.ResourcesOf(evt, domain.StateRetired, at)
	if err != nil {
		return err
	}
	return u.repo.ReleaseResources(ctx, evt.ResourceOrderID, retired, at.UTC())
}

func (u *resourceUseCase) ServiceActivationCompleted(ctx context.Context, evt domain.ServiceActivationEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	return u.repo.ActivateResources(ctx, evt.ExternalID, u.now().UTC())
}

func (u *resourceUseCase) GetResource(ctx context.Context, id string) (domain.Resource, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Resource{}, domain.ErrNotFound
	}
	return u.repo.GetResource(ctx, id)
}

func (u *resourceUseCase) ListResources(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Resource, int, error) {
	return u.repo.ListResources(ctx, f, offset, limit)
}
