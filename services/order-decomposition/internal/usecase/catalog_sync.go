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
	// missing holds the replica specifications the previous resync's listing lacked: only a
	// second consecutive absence is taken for a delete.
	missing map[string]struct{}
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

// Resync reconciles the replica with the catalog's complete listing (the REST client fails
// unless it paged to X-Total-Count). Updates are applied as events are, so an old listing never
// regresses a newer event. A specification the listing lacks cannot be told from one created
// after the listing was cut, or skipped by a page that shifted while it was read, so it is
// tombstoned only when the previous resync's listing lacked it too, never from an empty listing
// (a broken catalog), and at the replica's own lastUpdate as a resync tombstone (an inference, not
// a delete event): a newer event revives it, and so does any later listing that carries the
// specification, even with the same lastUpdate (it was never gone).
func (u *catalogSync) Resync(ctx context.Context) error {
	current, err := u.store.LoadCatalog(ctx)
	if err != nil {
		return err
	}
	if !current.Ready {
		return u.EnsureLoaded(ctx)
	}
	specs, err := u.source.ListSpecifications(ctx)
	if err != nil {
		return fmt.Errorf("service catalog unreachable: %w", err)
	}
	listed := make(map[string]struct{}, len(specs))
	for _, s := range specs {
		listed[s.ID] = struct{}{}
		if err := u.store.UpsertSpecification(ctx, s); err != nil {
			return err
		}
	}
	if len(specs) == 0 {
		slog.Warn("service catalog listed no specification: replica kept as it is")
		u.missing = nil
		return nil
	}
	missing := map[string]struct{}{}
	for _, s := range current.Specifications() {
		if _, ok := listed[s.ID]; ok {
			continue
		}
		if _, seen := u.missing[s.ID]; !seen {
			missing[s.ID] = struct{}{}
			continue
		}
		if err := u.store.TombstoneAbsentSpecification(ctx, s.ID, s.LastUpdate); err != nil {
			return err
		}
		slog.Warn("service catalog replica: specification gone from the catalog, tombstoned", "id", s.ID)
	}
	u.missing = missing
	return nil
}
