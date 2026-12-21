package ports

import (
	"context"
	"tmf/services/qualification/internal/core/domain"
)

// Primary Port (Use Case)
type CheckEligibilityUseCase interface {
	Execute(ctx context.Context, cmd domain.CheckEligibilityCommand) error
}

// Secondary Ports (Driven Adapters)

type GISClient interface {
	CheckPolygon(ctx context.Context, addr domain.Address) (bool, error)
}

type InventoryClient interface {
	GetPortCapacity(ctx context.Context, addr domain.Address) (int, error)
}

type CatalogClient interface {
	GetOffersByCategory(ctx context.Context, category string) ([]domain.EligibleCategory, error)
}

// ResultStore atomically persists the outcome of an eligibility check: the
// optional session and the outbox event announcing it are written in one
// transaction, so a crash can never save one without the other.
type ResultStore interface {
	// SaveResult stores session (skipped when nil) and event together. It
	// returns an error, leaving nothing written, if either insert fails.
	SaveResult(ctx context.Context, session *domain.QualificationSession, event domain.OutboxEvent) error
}
