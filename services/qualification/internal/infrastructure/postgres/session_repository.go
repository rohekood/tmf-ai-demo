package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"

	"github.com/google/uuid"
)

type sessionRepository struct {
	db *sql.DB
}

// nullableCustomerID maps an empty customer ID to a SQL NULL so anonymous
// availability checks satisfy the UUID column, while real IDs pass through.
func nullableCustomerID(customerID string) any {
	if customerID == "" {
		return nil
	}
	return customerID
}

// NewSessionRepository creates a new PostgreSQL-backed session repository
func NewSessionRepository(db *sql.DB) SessionRepository {
	return &sessionRepository{db: db}
}

// SessionRepository is the session persistence port plus the atomic result store.
type SessionRepository interface {
	ports.SessionRepository
	ports.ResultStore
}

// execer is the subset of *sql.DB and *sql.Tx used to write rows, so the same
// insert runs standalone or inside a transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// SystemUser is the audit identity of the qualification service's own workers (outbox relay)
// and of a message that carries no user.
var SystemUser = audituser.SystemUser("qualification")

// inAuditedTx runs fn in a transaction whose first statement sets app.current_user to user, so
// the audit trigger attributes every row fn changes. The setting is transaction-local
// (set_config(..., true)): it must be set on the transaction that writes, never on a separate
// pooled connection. fn's error rolls the transaction back.
func inAuditedTx(ctx context.Context, db *sql.DB, user string, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := setAuditUser(ctx, tx, user); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

func setAuditUser(ctx context.Context, db execer, user string) error {
	if _, err := db.ExecContext(ctx, `SELECT set_config('app.current_user', $1, true)`, user); err != nil {
		return fmt.Errorf("failed to set audit user: %w", err)
	}
	return nil
}

// auditUser is the acting user of a request-driven write: the identity on ctx, else the system user.
func auditUser(ctx context.Context) string {
	return audituser.FromContext(ctx, SystemUser)
}

// Create stores a new qualification session and returns its ID
func (r *sessionRepository) Create(ctx context.Context, session *domain.QualificationSession) (string, error) {
	err := inAuditedTx(ctx, r.db, auditUser(ctx), func(tx *sql.Tx) error {
		_, err := insertSession(ctx, tx, session, false)
		return err
	})
	if err != nil {
		return "", err
	}
	return session.ID, nil
}

// SaveResult writes the session (when non-nil) and the outbox event in a single
// transaction: either both are committed or neither is. It is idempotent on the
// session ID: if the session already exists, the earlier commit also stored the
// event, so the call succeeds without writing a duplicate. A session ID that
// exists with a different customer or address is domain.ErrSessionConflict.
func (r *sessionRepository) SaveResult(ctx context.Context, session *domain.QualificationSession, event domain.OutboxEvent) error {
	return inAuditedTx(ctx, r.db, auditUser(ctx), func(tx *sql.Tx) error {
		if session != nil {
			inserted, err := insertSession(ctx, tx, session, true)
			if err != nil {
				return err
			}
			if !inserted {
				// Redelivery: a previous attempt already committed this session together
				// with its outbox event (only the ack was lost). Nothing left to write,
				// provided it really is the same request.
				return verifySameRequest(ctx, tx, session)
			}
		}
		return insertOutboxEvent(ctx, tx, event)
	})
}

// verifySameRequest checks that the stored session for session.ID was created
// for the same customer and address.
//
// The comparison is deliberately byte-exact (Address is a struct of strings, no
// trimming or case folding): a redelivery carries the identical message, so any
// difference means a different request reusing the session id, which is a
// conflict (the use case dead-letters it). Normalising would silently accept a
// re-sent command with a cosmetically different address as "the same" and drop
// its event. The separate SELECT after the ON CONFLICT DO NOTHING no-op is kept
// on purpose: it runs only on the redelivery path, and the single-statement
// alternative (ON CONFLICT DO UPDATE ... RETURNING) would rewrite the row and
// fire the audit triggers on every redelivery.
func verifySameRequest(ctx context.Context, tx *sql.Tx, session *domain.QualificationSession) error {
	var customerID sql.NullString
	var addressJSON []byte
	if err := tx.QueryRowContext(ctx,
		`SELECT customer_id, address FROM qualification_sessions WHERE id = $1`, session.ID,
	).Scan(&customerID, &addressJSON); err != nil {
		return fmt.Errorf("failed to load existing session %s: %w", session.ID, err)
	}
	var stored domain.Address
	if err := json.Unmarshal(addressJSON, &stored); err != nil {
		return fmt.Errorf("failed to unmarshal address: %w", err)
	}
	if customerID.String != session.CustomerID || stored != session.Address {
		return fmt.Errorf("session %s: %w", session.ID, domain.ErrSessionConflict)
	}
	return nil
}

func insertOutboxEvent(ctx context.Context, db execer, event domain.OutboxEvent) error {
	headers := event.Headers
	if len(headers) == 0 {
		headers = json.RawMessage(`{}`)
	}
	status := event.Status
	if status == "" {
		status = domain.OutboxStatusPending
	}
	createdAt := event.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err := db.ExecContext(ctx, `
		INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, event.ID, event.RoutingKey, []byte(event.Payload), []byte(headers), status, createdAt)
	if err != nil {
		return fmt.Errorf("failed to insert outbox event: %w", err)
	}
	return nil
}

// insertSession stores the session. With skipExisting, a duplicate ID is not an
// error and inserted is false.
func insertSession(ctx context.Context, db execer, session *domain.QualificationSession, skipExisting bool) (inserted bool, err error) {
	// Generate ID if not provided
	if session.ID == "" {
		session.ID = uuid.New().String()
	}

	// Set timestamps
	session.CreatedAt = time.Now().UTC()
	if session.ExpiresAt.IsZero() {
		session.ExpiresAt = time.Now().UTC().Add(24 * time.Hour)
	}

	// Marshal address and qualified offers to JSON
	// Address holds only strings, so marshalling cannot fail.
	addressJSON, _ := json.Marshal(session.Address)

	offersJSON, err := json.Marshal(session.QualifiedOffers)
	if err != nil {
		return false, fmt.Errorf("failed to marshal qualified offers: %w", err)
	}

	query := `
		INSERT INTO qualification_sessions (
			id, customer_id, address, qualified_offers, status, created_at, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7)
	`
	if skipExisting {
		query += " ON CONFLICT (id) DO NOTHING"
	}

	res, err := db.ExecContext(ctx, query,
		session.ID,
		nullableCustomerID(session.CustomerID),
		addressJSON,
		offersJSON,
		session.Status,
		session.CreatedAt,
		session.ExpiresAt,
	)
	if err != nil {
		return false, fmt.Errorf("failed to create session: %w", err)
	}
	// lib/pq always reports rows affected for INSERT, so the error is unreachable.
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Get retrieves a qualification session by ID
func (r *sessionRepository) Get(ctx context.Context, sessionID string) (*domain.QualificationSession, error) {
	query := `
			SELECT id, customer_id, address, qualified_offers, status, created_at, expires_at
			FROM qualification_sessions
			WHERE id = $1
		`

	var session domain.QualificationSession
	var addressJSON, offersJSON []byte
	var customerID sql.NullString

	err := r.db.QueryRowContext(ctx, query, sessionID).Scan(
		&session.ID,
		&customerID,
		&addressJSON,
		&offersJSON,
		&session.Status,
		&session.CreatedAt,
		&session.ExpiresAt,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: %s", domain.ErrSessionNotFound, sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}
	session.CustomerID = customerID.String

	// Use UTC for time comparison
	session.ExpiresAt = session.ExpiresAt.UTC()
	session.CreatedAt = session.CreatedAt.UTC()

	// Unmarshal JSON fields
	if err := json.Unmarshal(addressJSON, &session.Address); err != nil {
		return nil, fmt.Errorf("failed to unmarshal address: %w", err)
	}

	if err := json.Unmarshal(offersJSON, &session.QualifiedOffers); err != nil {
		return nil, fmt.Errorf("failed to unmarshal qualified offers: %w", err)
	}

	return &session, nil
}

// Update updates an existing qualification session
func (r *sessionRepository) Update(ctx context.Context, session *domain.QualificationSession) error {
	// Address holds only strings, so marshalling cannot fail.
	addressJSON, _ := json.Marshal(session.Address)

	offersJSON, err := json.Marshal(session.QualifiedOffers)
	if err != nil {
		return fmt.Errorf("failed to marshal qualified offers: %w", err)
	}

	query := `
		UPDATE qualification_sessions
		SET customer_id = $2, address = $3, qualified_offers = $4, status = $5, expires_at = $6
		WHERE id = $1
	`

	return inAuditedTx(ctx, r.db, auditUser(ctx), func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, query,
			session.ID,
			nullableCustomerID(session.CustomerID),
			addressJSON,
			offersJSON,
			session.Status,
			session.ExpiresAt,
		)
		if err != nil {
			return fmt.Errorf("failed to update session: %w", err)
		}

		// lib/pq's RowsAffected never returns an error.
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			return fmt.Errorf("%w: %s", domain.ErrSessionNotFound, session.ID)
		}
		return nil
	})
}

// Delete removes a qualification session
func (r *sessionRepository) Delete(ctx context.Context, sessionID string) error {
	query := `DELETE FROM qualification_sessions WHERE id = $1`

	return inAuditedTx(ctx, r.db, auditUser(ctx), func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, query, sessionID)
		if err != nil {
			return fmt.Errorf("failed to delete session: %w", err)
		}

		// lib/pq's RowsAffected never returns an error.
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			return fmt.Errorf("%w: %s", domain.ErrSessionNotFound, sessionID)
		}
		return nil
	})
}

// FindExpired returns all sessions that have expired
func (r *sessionRepository) FindExpired(ctx context.Context) ([]*domain.QualificationSession, error) {
	query := `
		SELECT id, customer_id, address, qualified_offers, status, created_at, expires_at
		FROM qualification_sessions
		WHERE expires_at < $1
		ORDER BY expires_at ASC
	`

	rows, err := r.db.QueryContext(ctx, query, time.Now().UTC())
	if err != nil {
		return nil, fmt.Errorf("failed to query expired sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var sessions []*domain.QualificationSession

	for rows.Next() {
		var session domain.QualificationSession
		var addressJSON, offersJSON []byte
		var customerID sql.NullString

		err := rows.Scan(
			&session.ID,
			&customerID,
			&addressJSON,
			&offersJSON,
			&session.Status,
			&session.CreatedAt,
			&session.ExpiresAt,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan session: %w", err)
		}
		session.CustomerID = customerID.String

		if err := json.Unmarshal(addressJSON, &session.Address); err != nil {
			return nil, fmt.Errorf("failed to unmarshal address: %w", err)
		}

		if err := json.Unmarshal(offersJSON, &session.QualifiedOffers); err != nil {
			return nil, fmt.Errorf("failed to unmarshal qualified offers: %w", err)
		}

		sessions = append(sessions, &session)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	return sessions, nil
}
