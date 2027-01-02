package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
)

// maxLastError bounds the stored failure text; it names causes, never values.
const maxLastError = 500

// ErasureStore is the Postgres implementation of domain.ErasureStore and of the kit's erasure.TxRunner:
// the completion ledger (erasure_requests), the audit redaction and the outbox scrub of the erase.
type ErasureStore struct {
	db       *gorm.DB
	tm       *TransactionManager
	scrubCfg erasure.OutboxScrubConfig
}

var (
	_ domain.ErasureStore = (*ErasureStore)(nil)
	_ erasure.TxRunner    = (*ErasureStore)(nil)
)

// NewErasureStore builds the store. The outbox scrub matches the customer entity payloads
// (evt.customer.created, updated, stateChange) by their id and never touches the evt.customer.deleted
// row, which carries only the id.
func NewErasureStore(db *gorm.DB, tm *TransactionManager) *ErasureStore {
	return &ErasureStore{db: db, tm: tm, scrubCfg: erasure.OutboxScrubConfig{
		Match: "payload->>'id' = $1",
		Keep:  "routing_key = 'evt.customer.deleted'",
	}}
}

func (m erasureRequestModel) toDomain() domain.ErasureRequest {
	r := domain.ErasureRequest{
		RequestID: m.RequestID, CustomerRef: m.CustomerRef, IDEncrypted: m.IDEncrypted, KeyVersion: m.KeyVersion,
		State: domain.ErasureState(m.State), RequestedBy: m.RequestedBy, RequestedAt: m.RequestedAt,
		DeletedAt: m.DeletedAt, CompletedAt: m.CompletedAt, VoidedAt: m.VoidedAt,
		VoidReason: deref(m.VoidReason), VoidedBy: deref(m.VoidedBy), VoidApprovedBy: deref(m.VoidApprovedBy),
		Attempts: m.Attempts, LastAttemptAt: m.LastAttemptAt, LastError: deref(m.LastError),
	}
	// The columns are jsonb with a default and only this package writes them: a value that does not
	// decode is a corrupted row, and an empty ledger entry is the safe reading (never "confirmed").
	_ = json.Unmarshal(m.ExpectedServices, &r.ExpectedServices)
	_ = json.Unmarshal(m.Confirmations, &r.Confirmations)
	if r.Confirmations == nil {
		r.Confirmations = map[string]domain.ErasureConfirmation{}
	}
	return r
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func orNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func requestToModel(r domain.ErasureRequest) erasureRequestModel {
	services := r.ExpectedServices
	if services == nil {
		services = []string{}
	}
	confirmations := r.Confirmations
	if confirmations == nil {
		confirmations = map[string]domain.ErasureConfirmation{}
	}
	// A slice of strings and a map of plain structs always marshal.
	expected, _ := json.Marshal(services)
	confirmed, _ := json.Marshal(confirmations)
	return erasureRequestModel{
		RequestID: r.RequestID, CustomerRef: r.CustomerRef, IDEncrypted: r.IDEncrypted, KeyVersion: r.KeyVersion,
		State: string(r.State), RequestedBy: r.RequestedBy, RequestedAt: r.RequestedAt,
		DeletedAt: r.DeletedAt, CompletedAt: r.CompletedAt, VoidedAt: r.VoidedAt,
		VoidReason: orNil(r.VoidReason), VoidedBy: orNil(r.VoidedBy), VoidApprovedBy: orNil(r.VoidApprovedBy),
		ExpectedServices: expected, Confirmations: confirmed, Attempts: r.Attempts,
		LastAttemptAt: r.LastAttemptAt, LastError: orNil(r.LastError),
	}
}

// RecordIntent inserts the request unless the customer already has a committed one, which it returns.
// A deleted request is not reused: its customer is gone, and one that exists again needs a new erasure.
func (s *ErasureStore) RecordIntent(ctx context.Context, r domain.ErasureRequest) (domain.ErasureRequest, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.ErasureRequest{}, false, err
	}
	r.State = domain.ErasureCommitted
	m := requestToModel(r)
	res := tx.Clauses(clause.OnConflict{
		Columns:     []clause.Column{{Name: "customer_ref"}},
		TargetWhere: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "state = 'committed'"}}},
		DoNothing:   true,
	}).Create(&m)
	if res.Error != nil {
		return domain.ErasureRequest{}, false, fmt.Errorf("failed to record the erasure intent: %w", res.Error)
	}
	if res.RowsAffected == 1 {
		return m.toDomain(), true, nil
	}
	var open erasureRequestModel
	if err := tx.Where("customer_ref = ? AND state = 'committed'", r.CustomerRef).First(&open).Error; err != nil {
		return domain.ErasureRequest{}, false, fmt.Errorf("failed to read the committed erasure request: %w", err)
	}
	return open.toDomain(), false, nil
}

// FindErased returns the latest request of the customer_ref whose delete committed, or domain.ErrNotFound.
func (s *ErasureStore) FindErased(ctx context.Context, customerRef string) (*domain.ErasureRequest, error) {
	var models []erasureRequestModel
	err := GetTx(ctx, s.db).Where("customer_ref = ? AND state IN ('deleted', 'completed')", customerRef).
		Order("requested_at DESC").Limit(1).Find(&models).Error
	if err != nil {
		return nil, fmt.Errorf("failed to look up the erased request: %w", err)
	}
	if len(models) == 0 {
		return nil, domain.ErrNotFound
	}
	r := models[0].toDomain()
	return &r, nil
}

// Get returns the request, or domain.ErrNotFound.
func (s *ErasureStore) Get(ctx context.Context, requestID string) (*domain.ErasureRequest, error) {
	var m erasureRequestModel
	if err := GetTx(ctx, s.db).First(&m, "request_id = ?", requestID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("failed to get the erasure request: %w", err)
	}
	r := m.toDomain()
	return &r, nil
}

// Runnable returns the requests whose journal append and delete are still to run, oldest first.
func (s *ErasureStore) Runnable(ctx context.Context, limit int) ([]domain.ErasureRequest, error) {
	var models []erasureRequestModel
	err := GetTx(ctx, s.db).Where("state = ?", string(domain.ErasureCommitted)).
		Order("requested_at ASC").Limit(limit).Find(&models).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list the pending erasure requests: %w", err)
	}
	return mapSlice(models, erasureRequestModel.toDomain), nil
}

// RecordAttempt counts one failed (or refused) attempt and keeps the reason for the operator.
func (s *ErasureStore) RecordAttempt(ctx context.Context, requestID string, cause error) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	msg := ""
	if cause != nil {
		msg = cause.Error()
		if len(msg) > maxLastError {
			msg = msg[:maxLastError]
		}
	}
	return tx.Model(&erasureRequestModel{}).Where("request_id = ?", requestID).Updates(map[string]any{
		"attempts":        gorm.Expr("attempts + 1"),
		"last_attempt_at": gorm.Expr("NOW()"),
		"last_error":      orNil(msg),
	}).Error
}

// outcomeNothingFound is the outcome a service reports when it had nothing left to change.
const outcomeNothingFound = string(erasure.OutcomeNothingFound)

// AddConfirmation stores the confirmation on the customer's latest request, under its row lock. A
// nothing_found confirmation does not replace a stored retained or erased one of the same service.
func (s *ErasureStore) AddConfirmation(ctx context.Context, customerRef, service string, c domain.ErasureConfirmation) (bool, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return false, false, err
	}
	var m erasureRequestModel
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("customer_ref = ? AND state IN ('committed', 'deleted', 'completed')", customerRef).
		Order("requested_at DESC").Limit(1).Take(&m).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("failed to read the erasure request: %w", err)
	}
	r := m.toDomain()
	// A redelivery finds nothing left to change and reports nothing_found: it must not replace an
	// outcome that says what the erase did (retained or erased). Completion does not look at it.
	prev, had := r.Confirmations[service]
	keepPrev := had && c.Outcome == outcomeNothingFound && prev.Outcome != "" && prev.Outcome != outcomeNothingFound
	if !keepPrev {
		r.Confirmations[service] = c
	}
	updates := map[string]any{"confirmations": requestToModel(r).Confirmations}
	completed := r.State == domain.ErasureDeleted && len(r.MissingServices()) == 0
	if completed {
		updates["state"] = string(domain.ErasureCompleted)
		updates["completed_at"] = gorm.Expr("NOW()")
	}
	if err := tx.Model(&erasureRequestModel{}).Where("request_id = ?", r.RequestID).Updates(updates).Error; err != nil {
		return false, false, fmt.Errorf("failed to store the confirmation: %w", err)
	}
	return true, completed, nil
}

// RecordVoid keeps who voided the request, why and who approved it (the state itself is set by the guard).
func (s *ErasureStore) RecordVoid(ctx context.Context, requestID, reason, voidedBy, approvedBy string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Model(&erasureRequestModel{}).Where("request_id = ?", requestID).Updates(map[string]any{
		"void_reason": reason, "voided_by": voidedBy, "void_approved_by": orNil(approvedBy),
	}).Error
}

// Restore recreates the request as deleted with no confirmation: a restore rolled the ledger back, and
// the consumers are asked again. A committed request of the same customer under another id is reused.
func (s *ErasureStore) Restore(ctx context.Context, r domain.ErasureRequest) (string, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	r.State, r.DeletedAt, r.CompletedAt, r.VoidedAt = domain.ErasureDeleted, &now, nil, nil
	r.Confirmations, r.Attempts, r.LastAttemptAt, r.LastError = nil, 0, nil, ""
	m := requestToModel(r)
	// Find with a limit, not Take: a missing row is the normal case and must not be logged as an error.
	var open []erasureRequestModel
	err = tx.Where("customer_ref = ? AND state = 'committed' AND request_id <> ?", r.CustomerRef, r.RequestID).Limit(1).Find(&open).Error
	if err != nil {
		return "", fmt.Errorf("failed to read the committed erasure request: %w", err)
	}
	if len(open) == 1 {
		m.RequestID = open[0].RequestID
	}
	// An existing row (restored from a backup in any state) is reset; a missing one is created.
	if err := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "request_id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"state", "deleted_at", "completed_at", "voided_at", "expected_services", "confirmations",
			"attempts", "last_attempt_at", "last_error",
		}),
	}).Create(&m).Error; err != nil {
		return "", fmt.Errorf("failed to restore the erasure request: %w", err)
	}
	return m.RequestID, nil
}

// Counts returns the open requests and how many are older than overdueAfter.
func (s *ErasureStore) Counts(ctx context.Context, overdueAfter time.Duration) (int, int, error) {
	var row struct{ Pending, Overdue int }
	err := GetTx(ctx, s.db).Raw(`SELECT count(*) AS pending, count(*) FILTER (WHERE requested_at < ?) AS overdue
		FROM erasure_requests WHERE state IN ('committed', 'deleted')`, time.Now().Add(-overdueAfter)).Scan(&row).Error
	if err != nil {
		return 0, 0, fmt.Errorf("failed to count the open erasure requests: %w", err)
	}
	return row.Pending, row.Overdue, nil
}

// CustomerIDs returns up to limit customer ids greater than after, in order.
func (s *ErasureStore) CustomerIDs(ctx context.Context, after string, limit int) ([]string, error) {
	var ids []string
	err := GetTx(ctx, s.db).Model(&customerModel{}).Where("id > ?", after).Order("id ASC").Limit(limit).Pluck("id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list customer ids: %w", err)
	}
	return ids, nil
}

// RedactAudit runs audit.redact_subject (migration 000016) and returns the rows it redacted.
func (s *ErasureStore) RedactAudit(ctx context.Context, customerID, tombstoneID string) (int64, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return 0, err
	}
	var rows int64
	if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstoneID).Scan(&rows).Error; err != nil {
		return 0, fmt.Errorf("failed to redact the audit rows: %w", err)
	}
	return rows, nil
}

// stripOutboxIdentity matches the rows the scrub matches (the customer entity payloads and the
// evt.customer.deleted row, which carries the id) and drops the acting user's headers.
const stripOutboxIdentity = `UPDATE outbox_events SET headers = headers - 'user' - 'X-User-ID' - 'x-user-id'
	WHERE payload->>'id' = $1 AND headers IS NOT NULL`

// StripOutboxIdentity removes the acting user's headers from every outbox row of the customer.
func (s *ErasureStore) StripOutboxIdentity(ctx context.Context, customerID string) (int64, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return 0, err
	}
	res := tx.Exec(stripOutboxIdentity, customerID)
	if res.Error != nil {
		return 0, fmt.Errorf("failed to strip the outbox identity headers: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// ScrubOutbox scrubs the customer's own outbox rows and returns how many it changed.
func (s *ErasureStore) ScrubOutbox(ctx context.Context, customerID string, retention time.Duration) (int64, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return 0, err
	}
	stmt, err := erasure.OutboxScrubStatement(s.scrubCfg)
	if err != nil {
		return 0, fmt.Errorf("failed to render the outbox scrub: %w", err)
	}
	res := tx.Exec(stmt, customerID, erasure.IntervalArg(retention))
	if res.Error != nil {
		return 0, fmt.Errorf("failed to scrub the outbox rows: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// LockParty takes pg_advisory_xact_lock on a 64-bit hash of the party id, held until the transaction
// ends. A hash collision of two party ids only makes their erasures wait for each other.
func (s *ErasureStore) LockParty(ctx context.Context, partyID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "customer-erasure-party:"+partyID).Error; err != nil {
		return fmt.Errorf("failed to lock the party: %w", err)
	}
	return nil
}

// LockCustomer takes pg_advisory_xact_lock on a 64-bit hash of the customer_ref, held until the
// transaction ends. A hash collision of two refs only makes their transactions wait for each other.
func (s *ErasureStore) LockCustomer(ctx context.Context, customerRef string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "customer-erasure-ref:"+customerRef).Error; err != nil {
		return fmt.Errorf("failed to lock the customer: %w", err)
	}
	return nil
}

// PruneLedger deletes the completed and voided requests that ended before the cutoff (completed_at,
// or voided_at for a voided one). A committed or deleted request is pending and never pruned.
func (s *ErasureStore) PruneLedger(ctx context.Context, cutoff time.Time) (int64, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return 0, err
	}
	res := tx.Exec(`DELETE FROM erasure_requests
		WHERE (state = 'completed' AND completed_at < ?) OR (state = 'voided' AND voided_at < ?)`, cutoff, cutoff)
	if res.Error != nil {
		return 0, fmt.Errorf("failed to prune the erasure ledger: %w", res.Error)
	}
	return res.RowsAffected, nil
}

// InTx implements erasure.TxRunner: fn runs in one transaction of the TransactionManager (so the
// audit user is set and the repositories find the transaction in the context).
func (s *ErasureStore) InTx(ctx context.Context, fn func(ctx context.Context, tx erasure.StateTx) error) error {
	return s.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		// RunInTransaction put the transaction in ctx: GetTx finds it and never falls back to the pool.
		return fn(ctx, stateTx{tx: GetTx(ctx, s.db)})
	})
}

// stateTx reads and sets a request's state on the open transaction.
type stateTx struct{ tx *gorm.DB }

// LockState re-reads the state under the row lock (SELECT ... FOR UPDATE).
func (t stateTx) LockState(_ context.Context, requestID string) (erasure.State, error) {
	var m erasureRequestModel
	err := t.tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("state").Take(&m, "request_id = ?", requestID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("failed to lock the erasure request: %w", err)
	}
	return erasure.State(m.State), nil
}

// SetState moves the request to s and stamps the matching time column.
func (t stateTx) SetState(_ context.Context, requestID string, s erasure.State) error {
	updates := map[string]any{"state": string(s), "last_error": nil}
	switch s {
	case erasure.StateDeleted:
		updates["deleted_at"] = gorm.Expr("NOW()")
	case erasure.StateCompleted:
		updates["completed_at"] = gorm.Expr("NOW()")
	case erasure.StateVoided:
		updates["voided_at"] = gorm.Expr("NOW()")
	}
	res := t.tx.Model(&erasureRequestModel{}).Where("request_id = ?", requestID).Updates(updates)
	if res.Error != nil {
		return fmt.Errorf("failed to set the erasure request state: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}
