package postgres_test

import (
	"context"
	"database/sql"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/infrastructure/postgres"
)

// runTx runs fn in a transaction opened by the transaction manager, as a use case does.
func runTx(db *sql.DB, ctx context.Context, fn func(ctx context.Context) error) error {
	return postgres.NewTxManager(db).Run(ctx, fn)
}

// saveResult composes the two repository calls the eligibility use case makes in one
// transaction: the session (skipped when nil) and the outbox event. A session that already
// exists means the earlier attempt also stored the event, so nothing more is written.
func saveResult(db *sql.DB, ctx context.Context, session *domain.QualificationSession, event domain.OutboxEvent) error {
	sessions, outbox := postgres.NewSessionRepository(db), postgres.NewOutboxRepository(db)
	return runTx(db, ctx, func(ctx context.Context) error {
		if session != nil {
			inserted, err := sessions.CreateIfAbsent(ctx, session)
			if err != nil || !inserted {
				return err
			}
		}
		return outbox.Add(ctx, event)
	})
}
