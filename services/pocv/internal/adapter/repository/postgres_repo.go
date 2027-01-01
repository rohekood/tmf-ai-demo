package repository

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/pocv/internal/core/domain"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var terminalStatuses = []string{string(domain.SagaStatusCompleted), string(domain.SagaStatusFailed), string(domain.SagaStatusTimedOut)}

type SagaRepository struct {
	db *gorm.DB
	// keys, when set, make every write that could recreate an erased customer's data check the
	// tombstone ledger first (docs/architecture/PERSONAL_DATA.md s.4.5); see WithErasureKeys.
	keys *erasure.Keys
}

// Option configures a SagaRepository.
type Option func(*SagaRepository)

// WithErasureKeys turns on the tombstone ledger checks: a saga created for an erased customer is
// dropped, and a saga of an erased customer that reaches a terminal state is anonymised as it is
// saved. The service always sets it; without it (unit tests on another database) nothing is checked.
func WithErasureKeys(keys *erasure.Keys) Option { return func(r *SagaRepository) { r.keys = keys } }

func NewSagaRepository(db *gorm.DB, opts ...Option) *SagaRepository {
	r := &SagaRepository{db: db}
	for _, o := range opts {
		o(r)
	}
	return r
}

// getDB is the transaction the use case opened (TransactionManager.Run) when ctx carries one,
// else the plain connection. Reads only: writes take WriteTx, which refuses a bare context.
func (r *SagaRepository) getDB(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }

// GetActiveByCartID returns the cart's saga that has not reached a terminal
// status. Finished sagas do not hold the cart, so a new checkout may start.
func (r *SagaRepository) GetActiveByCartID(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
	var dao SagaTable
	if err := r.getDB(ctx).First(&dao, "cart_id = ? AND status NOT IN ?", cartID, terminalStatuses).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainSaga(&dao), nil
}

// GetCompletedByCartID returns a COMPLETED saga of the cart, or nil: the cart was already
// checked out, which GetActiveByCartID (finished sagas do not hold the cart) does not tell.
func (r *SagaRepository) GetCompletedByCartID(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
	var dao SagaTable
	if err := r.getDB(ctx).First(&dao, "cart_id = ? AND status = ?", cartID, string(domain.SagaStatusCompleted)).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainSaga(&dao), nil
}

const (
	pgUniqueViolation = "23505"
	activeCartIndex   = "uq_saga_instances_active_cart"
)

// isActiveCartViolation reports whether err is the unique violation on the
// cart's single active-saga slot (not any other unique constraint).
func isActiveCartViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation && pgErr.ConstraintName == activeCartIndex
}

// Create stores the saga and its outbox events on the transaction in ctx (the use case runs it
// in TransactionManager.Run, which also sets the audit user), so both are committed or neither
// is. It returns an error wrapping domain.ErrActiveSagaExists when the cart already has an
// active saga.
func (r *SagaRepository) Create(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	dao := toDAOSaga(saga)
	outbox := toDAOOutbox(events)

	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	// A checkout of an erased customer (a command or a quote handover that arrived after the
	// erase) stores nothing: no saga, no command for a provider (PERSONAL_DATA.md s.4.5).
	if erased, err := r.erasedCustomer(tx, saga, true); err != nil || erased {
		if erased {
			slog.WarnContext(ctx, "Saga not stored: its customer was erased", "sagaId", saga.ID, "cartId", saga.CartID)
		}
		return err
	}
	if err := tx.Create(dao).Error; err != nil {
		if isActiveCartViolation(err) {
			return fmt.Errorf("%w: %w", domain.ErrActiveSagaExists, err)
		}
		return err
	}
	if len(outbox) > 0 {
		return tx.Create(&outbox).Error
	}
	return nil
}

func (r *SagaRepository) Get(ctx context.Context, id string) (*domain.SagaInstance, error) {
	var dao SagaTable
	if err := r.getDB(ctx).First(&dao, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainSaga(&dao), nil
}

// GetForUpdate is Get with a row lock: the saga stays locked until the transaction
// opened by TransactionManager.Run commits or rolls back. Outside a transaction the lock is
// released at once, so callers must use it inside Run.
func (r *SagaRepository) GetForUpdate(ctx context.Context, id string) (*domain.SagaInstance, error) {
	var dao SagaTable
	if err := r.getDB(ctx).Clauses(clause.Locking{Strength: "UPDATE"}).First(&dao, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainSaga(&dao), nil
}

// Update saves the saga and stores its outbox events on the transaction in ctx (see Create).
func (r *SagaRepository) Update(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	dao := toDAOSaga(saga)
	outbox := toDAOOutbox(events)

	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	// A saga of an erased customer that reaches a terminal state is anonymised as it is saved: the
	// erase let it finish first (PERSONAL_DATA.md s.4.5). The saga row is locked by the caller, and
	// the erase locks it too, so one of the two sees the other's commit.
	late, err := r.lateErase(tx, saga, dao)
	if err != nil {
		return err
	}
	if err := tx.Save(dao).Error; err != nil {
		return err
	}
	if len(outbox) > 0 {
		if err := tx.Create(&outbox).Error; err != nil {
			return err
		}
	}
	if late != nil {
		return late.finish(tx)
	}
	return nil
}

// ListStalePendingIDs lists the sagas in one of statuses not updated since cutoff
// (oldest first, at most limit). The read is lock-free: the monitor re-reads and
// re-checks each saga under SELECT ... FOR UPDATE, which is what keeps two
// replicas from timing out the same saga twice.
func (r *SagaRepository) ListStalePendingIDs(ctx context.Context, statuses []domain.SagaStatus, cutoff time.Time, limit int) ([]string, error) {
	var ids []string
	err := stalePendingQuery(r.getDB(ctx), statuses, cutoff, limit).Pluck("id", &ids).Error
	return ids, err
}

// stalePendingQuery is the ListStalePendingIDs query without its terminal call,
// shared with the test that EXPLAINs it so the two cannot drift apart.
func stalePendingQuery(db *gorm.DB, statuses []domain.SagaStatus, cutoff time.Time, limit int) *gorm.DB {
	names := make([]string, len(statuses))
	for i, s := range statuses {
		names[i] = string(s)
	}
	return db.Model(&SagaTable{}).
		Where("status IN ? AND updated_at < ?", names, cutoff).
		Order("updated_at ASC").Limit(limit)
}

// ListHeld lists the HELD sagas with an id above afterID in id order, at most limit (one keyset
// page for the saga monitor's review SLA). The read is lock-free: the monitor re-reads and
// re-checks each saga under SELECT ... FOR UPDATE before it acts.
func (r *SagaRepository) ListHeld(ctx context.Context, afterID string, limit int) ([]*domain.SagaInstance, error) {
	var rows []SagaTable
	err := r.getDB(ctx).Where("status = ? AND id > ?", string(domain.SagaStatusHeld), afterID).
		Order("id ASC").Limit(limit).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	sagas := make([]*domain.SagaInstance, len(rows))
	for i := range rows {
		sagas[i] = toDomainSaga(&rows[i])
	}
	return sagas, nil
}

func (r *SagaRepository) CreateAlias(ctx context.Context, aliasID, sagaID string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&SagaAliasTable{AliasID: aliasID, SagaID: sagaID}).Error
}

func (r *SagaRepository) GetByAlias(ctx context.Context, aliasID string) (*domain.SagaInstance, error) {
	var alias SagaAliasTable
	if err := r.getDB(ctx).First(&alias, "alias_id = ?", aliasID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return r.Get(ctx, alias.SagaID)
}
