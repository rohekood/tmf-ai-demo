package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"
)

type catalogSync struct {
	store  ports.CatalogStore
	source ports.CatalogSource
	now    func() time.Time
}

// NewCatalogSyncUseCase returns the use case that replicates the service catalog into store:
// from its events, and once from source (the catalog seeds specifications that publish no event,
// and an event published before this service's queue existed is gone).
func NewCatalogSyncUseCase(store ports.CatalogStore, source ports.CatalogSource) ports.CatalogSyncUseCase {
	return &catalogSync{store: store, source: source, now: time.Now}
}

func (u *catalogSync) SpecificationChanged(ctx context.Context, spec domain.ServiceSpec) error {
	return u.store.UpsertSpecification(ctx, spec)
}

func (u *catalogSync) SpecificationDeleted(ctx context.Context, id string, at time.Time) error {
	return u.store.RemoveSpecification(ctx, id, at)
}

// EnsureLoaded loads every specification of the catalog into the replica, then marks the replica
// loaded: a failure part way leaves it unmarked (the writes are idempotent, the next attempt
// repeats them), so orders keep being retried rather than decomposed against half a catalog.
func (u *catalogSync) EnsureLoaded(ctx context.Context) error {
	current, err := u.store.LoadCatalog(ctx)
	if err != nil {
		return err
	}
	if current.Ready {
		return nil
	}
	specs, err := u.source.ListSpecifications(ctx)
	if err != nil {
		return fmt.Errorf("service catalog unreachable: %w", err)
	}
	for _, s := range specs {
		if err := u.store.UpsertSpecification(ctx, s); err != nil {
			return err
		}
	}
	if err := u.store.MarkCatalogLoaded(ctx, u.now().UTC()); err != nil {
		return err
	}
	slog.Info("service catalog replica loaded", "specifications", len(specs))
	return nil
}
