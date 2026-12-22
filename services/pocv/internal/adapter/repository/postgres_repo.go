package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/services/pocv/internal/core/domain"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type txContextKey struct{}

var transactionContextKey txContextKey

func WithTx(ctx context.Context, tx *gorm.DB) context.Context {
	return context.WithValue(ctx, transactionContextKey, tx)
}

func DBFromContext(ctx context.Context) (*gorm.DB, bool) {
	if tx, ok := ctx.Value(transactionContextKey).(*gorm.DB); ok {
		return tx, true
	}
	return nil, false
}

var terminalStatuses = []string{string(domain.SagaStatusCompleted), string(domain.SagaStatusFailed), string(domain.SagaStatusTimedOut)}

// SystemUser is the audit identity of POCV's own workers (outbox relay, timeout monitor) and of
// a message that carries no user (provider replies).
var SystemUser = audituser.SystemUser("pocv")

// SetAuditUser makes the audit trigger attribute every row change of tx to user. The setting is
// transaction-local (set_config(..., true)): it only reaches writes made on tx, so it must run
// on the transaction that does the writing.
func SetAuditUser(tx *gorm.DB, user string) error {
	return tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error
}

type SagaRepository struct {
	db *gorm.DB
}

func NewSagaRepository(db *gorm.DB) *SagaRepository {
	return &SagaRepository{db: db}
}

// Helper to retrieve TX from context or use default DB
func (r *SagaRepository) getDB(ctx context.Context) *gorm.DB {
	tx, ok := DBFromContext(ctx)
	if ok {
		return tx
	}
	return r.db.WithContext(ctx)
}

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

// Create stores the saga and its outbox events. It returns an error wrapping
// domain.ErrActiveSagaExists when the cart already has an active saga.
func (r *SagaRepository) Create(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	dao := toDAOSaga(saga)
	outbox := toDAOOutbox(events)

	return r.getDB(ctx).Transaction(func(tx *gorm.DB) error {
		if err := SetAuditUser(tx, audituser.FromContext(ctx, SystemUser)); err != nil {
			return err
		}
		if err := tx.Create(dao).Error; err != nil {
			if isActiveCartViolation(err) {
				return fmt.Errorf("%w: %w", domain.ErrActiveSagaExists, err)
			}
			return err
		}
		if len(outbox) > 0 {
			if err := tx.Create(&outbox).Error; err != nil {
				return err
			}
		}
		return nil
	})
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
// opened by InTx commits or rolls back. Outside a transaction the lock is released
// at once, so callers must use it inside InTx.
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

// InTx runs fn in a transaction (a savepoint when ctx already carries one).
func (r *SagaRepository) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	return r.getDB(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(WithTx(ctx, tx))
	})
}

func (r *SagaRepository) Update(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	dao := toDAOSaga(saga)
	outbox := toDAOOutbox(events)

	return r.getDB(ctx).Transaction(func(tx *gorm.DB) error {
		if err := SetAuditUser(tx, audituser.FromContext(ctx, SystemUser)); err != nil {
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
		return nil
	})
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

func (r *SagaRepository) CreateAlias(ctx context.Context, aliasID, sagaID string) error {
	return r.getDB(ctx).Clauses(clause.OnConflict{DoNothing: true}).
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
