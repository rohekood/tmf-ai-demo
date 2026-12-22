package ports

import (
	"context"
	"tmf/services/qualification/internal/core/domain"
)

// SessionRepository defines the interface for persisting qualification sessions. Writes join
// the transaction in ctx; use cases call them inside TransactionManager.Run.
type SessionRepository interface {
	// Create stores a new qualification session and returns its ID
	Create(ctx context.Context, session *domain.QualificationSession) (string, error)

	// CreateIfAbsent stores session unless one with its ID exists (inserted is then false).
	// An existing session must be for the same customer and address, otherwise it returns
	// domain.ErrSessionConflict: an ID reused by a different request.
	CreateIfAbsent(ctx context.Context, session *domain.QualificationSession) (inserted bool, err error)

	// Get retrieves a qualification session by ID
	Get(ctx context.Context, sessionID string) (*domain.QualificationSession, error)

	// Update updates an existing qualification session
	Update(ctx context.Context, session *domain.QualificationSession) error

	// Delete removes a qualification session
	Delete(ctx context.Context, sessionID string) error

	// FindExpired returns all sessions that have expired
	FindExpired(ctx context.Context) ([]*domain.QualificationSession, error)
}
