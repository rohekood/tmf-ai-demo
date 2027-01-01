package ports

import (
	"context"
	"tmf/services/qualification/internal/core/domain"
)

// SessionRepository defines the interface for persisting qualification sessions. Writes join
// the transaction in ctx; use cases call them inside TransactionManager.Run.
type SessionRepository interface {
	// CreateIfAbsent stores session unless one with its ID exists (inserted is then false).
	// An existing session must be for the same customer and address, otherwise it returns
	// domain.ErrSessionConflict: an ID reused by a different request.
	CreateIfAbsent(ctx context.Context, session *domain.QualificationSession) (inserted bool, err error)

	// Get retrieves a qualification session by ID
	Get(ctx context.Context, sessionID string) (*domain.QualificationSession, error)

	// FindExpired returns all sessions that have expired
	FindExpired(ctx context.Context) ([]*domain.QualificationSession, error)
}

// SessionPruner is the retention of the sessions (docs/ARCHITECTURE.md, "Retention of the
// sessions"): it deletes those that expired longer ago than the grace period and returns how
// many it deleted.
type SessionPruner interface {
	Prune(ctx context.Context) (int64, error)
}
