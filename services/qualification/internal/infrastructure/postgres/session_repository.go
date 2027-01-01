package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"

	"github.com/google/uuid"
)

type sessionRepository struct {
	db   *sql.DB
	keys *erasure.Keys // nil: no ledger check (the erasure consumer is off)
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
func NewSessionRepository(db *sql.DB, opts ...Option) ports.SessionRepository {
	return &sessionRepository{db: db, keys: apply(opts).keys}
}

// CreateIfAbsent stores the session unless one with its ID exists, which means an earlier
// attempt already committed it (and the outbox event written with it) and only the ack was
// lost: inserted is false, provided it really is the same request. A session ID that exists
// with a different customer or address is domain.ErrSessionConflict. A session of an erased
// customer (the tombstone ledger) is not stored: domain.ErrCustomerErased.
func (r *sessionRepository) CreateIfAbsent(ctx context.Context, session *domain.QualificationSession) (bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, err
	}
	// The check holds the customer's lock until the commit, so it cannot race the erase.
	gone, err := erased(ctx, r.keys, tx, session.CustomerID)
	if err != nil {
		return false, err
	}
	if gone {
		return false, domain.ErrCustomerErased
	}
	inserted, err := insertSession(ctx, tx, session)
	if err != nil || inserted {
		return inserted, err
	}
	return false, verifySameRequest(ctx, tx, session)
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
func verifySameRequest(ctx context.Context, tx DBTX, session *domain.QualificationSession) error {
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

// insertSession stores the session; a duplicate ID is not an error, inserted is then false.
func insertSession(ctx context.Context, db DBTX, session *domain.QualificationSession) (inserted bool, err error) {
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
		ON CONFLICT (id) DO NOTHING
	`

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

// Get retrieves a qualification session by ID. A session past its expires_at is refused with
// domain.ErrSessionExpired until the retention job deletes it (then it is not found): the test is
// made by the database, with the clock the pruner uses (dbNowUTC), not by the replica's.
func (r *sessionRepository) Get(ctx context.Context, sessionID string) (*domain.QualificationSession, error) {
	query := `
			SELECT id, customer_id, address, qualified_offers, status, created_at, expires_at,
			       expires_at < ` + dbNowUTC + `
			FROM qualification_sessions
			WHERE id = $1
		`

	var session domain.QualificationSession
	var addressJSON, offersJSON []byte
	var customerID sql.NullString
	var expired bool

	err := GetTx(ctx, r.db).QueryRowContext(ctx, query, sessionID).Scan(
		&session.ID,
		&customerID,
		&addressJSON,
		&offersJSON,
		&session.Status,
		&session.CreatedAt,
		&session.ExpiresAt,
		&expired,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: %s", domain.ErrSessionNotFound, sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}
	if expired {
		return nil, fmt.Errorf("%w: %s", domain.ErrSessionExpired, sessionID)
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

// FindExpired returns all sessions that have expired (by the database clock, like Get)
func (r *sessionRepository) FindExpired(ctx context.Context) ([]*domain.QualificationSession, error) {
	query := `
		SELECT id, customer_id, address, qualified_offers, status, created_at, expires_at
		FROM qualification_sessions
		WHERE expires_at < ` + dbNowUTC + `
		ORDER BY expires_at ASC
	`

	rows, err := GetTx(ctx, r.db).QueryContext(ctx, query)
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
