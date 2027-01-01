// Package ports declares what the use case needs from the outside: the decomposition repository.
package ports

import (
	"context"
	"time"

	"tmf/services/order-decomposition/internal/core/domain"
)

// Repository is the secondary port: the stored decompositions and the transactional outbox.
type Repository interface {
	// SaveDecomposition stores d unless one already exists for the same OrderID and, only then and
	// in the same transaction, queues the event build returns for the decomposition as stored (when
	// not nil), so a redelivered event stores and queues nothing twice. It reports whether d was
	// stored. When the customer was erased (the tombstone ledger, docs/architecture/PERSONAL_DATA.md
	// s.4.5) the decomposition is stored anonymised, under a tombstone id of its own, and build is
	// given that one: the event never names the erased customer.
	SaveDecomposition(ctx context.Context, d domain.Decomposition, build func(domain.Decomposition) *domain.OutboxEvent) (bool, error)
	// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many
	// it removed; PENDING rows are never deleted.
	PruneOutbox(ctx context.Context, before time.Time) (int64, error)
}

// DecompositionUseCase is the primary port.
type DecompositionUseCase interface {
	// OrderCompleted handles evt.order.management.completed: it decomposes the order's items and
	// queues cmd.service.order.create (idempotent per order). domain.ErrInvalidEvent marks an
	// event that can never succeed.
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
	// TerminationRequested handles evt.order.management.termination.requested: it decomposes the
	// delete items into a service order whose items take the products' services down and queues
	// cmd.service.order.create (idempotent per order). The event has the shape of the completed one.
	TerminationRequested(ctx context.Context, evt domain.OrderCompletedEvent) error
}

// CatalogStore is the replica of the service catalog (TMF633 ServiceSpecification) the
// decomposition rules are read from. Every change is ordered by the catalog's own clock, so the
// events (at-least-once, possibly out of order) and the initial load can be applied in any order.
type CatalogStore interface {
	// UpsertSpecification stores spec unless the replica holds a newer version of it (a
	// LastUpdate after spec's) or a delete newer than spec.
	UpsertSpecification(ctx context.Context, spec domain.ServiceSpec) error
	// RemoveSpecification records the delete of id at the catalog's time, unless the replica
	// holds a newer version of it; a delete for an unknown id is kept so a late older update
	// cannot bring it back.
	RemoveSpecification(ctx context.Context, id string, at time.Time) error
	// TombstoneAbsentSpecification records a resync's inference that id is gone from the
	// catalog, stamped at the replica's own lastUpdate. Unlike RemoveSpecification it is not
	// authoritative: it never overwrites an existing tombstone, and a later UpsertSpecification
	// whose LastUpdate is equal or newer revives it (a delete event's tombstone is revived only
	// by a strictly newer one).
	TombstoneAbsentSpecification(ctx context.Context, id string, at time.Time) error
	// LoadCatalog returns the replica: the specifications not deleted, and whether the initial
	// load completed (Catalog.Ready).
	LoadCatalog(ctx context.Context) (domain.Catalog, error)
	// MarkCatalogLoaded records that the initial load completed at the given time.
	MarkCatalogLoaded(ctx context.Context, at time.Time) error
}

// CatalogSource reads the service catalog's current specifications, all of them.
type CatalogSource interface {
	ListSpecifications(ctx context.Context) ([]domain.ServiceSpec, error)
}

// CatalogSyncUseCase keeps the replica of the service catalog current.
type CatalogSyncUseCase interface {
	// SpecificationChanged applies evt.service.specification.created|updated.
	SpecificationChanged(ctx context.Context, spec domain.ServiceSpec) error
	// SpecificationDeleted applies evt.service.specification.deleted.
	SpecificationDeleted(ctx context.Context, id string, at time.Time) error
	// EnsureLoaded does the initial load from the catalog when the replica has none; it does
	// nothing when the replica was loaded before. An unreachable catalog is returned as an
	// error: the caller retries.
	EnsureLoaded(ctx context.Context) error
	// Resync reconciles the replica with the catalog's REST listing, to heal a specification
	// event that was lost (purged queue) or dead-lettered: it upserts every listed
	// specification (ordered by lastUpdate, so it never regresses a newer event) and tombstones
	// a replica specification that two consecutive complete, non-empty listings both lack. On
	// an unloaded replica it does the initial load instead.
	Resync(ctx context.Context) error
}
