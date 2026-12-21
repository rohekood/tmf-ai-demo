package repository

import (
	"context"
	"errors"

	"tmf/services/pocv/internal/core/domain"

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

var terminalStatuses = []string{string(domain.SagaStatusCompleted), string(domain.SagaStatusFailed)}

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

func (r *SagaRepository) Create(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	dao := toDAOSaga(saga)
	outbox := toDAOOutbox(events)

	return r.getDB(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(dao).Error; err != nil {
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

func (r *SagaRepository) Update(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	dao := toDAOSaga(saga)
	outbox := toDAOOutbox(events)

	return r.getDB(ctx).Transaction(func(tx *gorm.DB) error {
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

// legacyCartConstraints are the unique constraints on saga_instances.cart_id
// that older schemas (SQL migration 000001 and the earlier GORM tag) created.
// They allowed only one saga per cart ever, which would make a new checkout
// impossible once a saga is terminal.
var legacyCartConstraints = []string{"saga_instances_cart_id_key", "uni_saga_instances_cart_id"}

// Migrate brings the schema up to date: it drops the legacy per-cart unique
// constraint, then auto-migrates the tables (which creates the partial unique
// index allowing one non-terminal saga per cart, and saga_aliases).
func Migrate(db *gorm.DB) error {
	for _, name := range legacyCartConstraints {
		if err := db.Exec("ALTER TABLE IF EXISTS saga_instances DROP CONSTRAINT IF EXISTS " + name).Error; err != nil {
			return err
		}
	}
	return db.AutoMigrate(&SagaTable{}, &SagaAliasTable{}, &OutboxTable{})
}
