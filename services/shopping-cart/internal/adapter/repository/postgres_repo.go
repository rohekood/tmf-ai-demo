package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type postgresCartRepo struct {
	db *gorm.DB
}

func NewCartRepository(db *gorm.DB) ports.CartRepository {
	return &postgresCartRepo{db: db}
}

// WithUser executes the function within a transaction context that has app.current_user set.
func (r *postgresCartRepo) WithUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	// The consumer stores the X-User-ID header under the typed rabbitmq.ContextKeyUserID.
	userID, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
	if userID == "" {
		userID = "system"
	}

	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", userID).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

func (r *postgresCartRepo) Get(ctx context.Context, id string) (*domain.Cart, error) {
	var dao CartTable
	err := r.db.WithContext(ctx).Preload("Items").First(&dao, "id = ?", id).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("db get failed: %w", err)
	}
	return toDomainCart(&dao), nil
}

// outboxHeaders returns the headers stored on the outbox rows Save writes, per the GAP-012
// contract (docs/design/01_architecture_eda.md s.4.2): a JSON object with the keys user,
// X-User-ID (the acting user, from the consumed X-User-ID or the BFF's user) and X-Correlation-ID
// (of the message being handled). The Authorization bearer token is never stored, because the row
// sits at rest in the database; the relay re-attaches only these keys. nil when ctx holds none.
func outboxHeaders(ctx context.Context) []byte {
	headers := map[string]string{}
	user, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
	if user == "" {
		user, _ = ctx.Value(rabbitmq.ContextKeyUser).(string)
	}
	if user != "" {
		headers[rabbitmq.HeaderUser] = user
		headers[rabbitmq.HeaderUserID] = user
	}
	if corr, _ := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); corr != "" {
		headers[rabbitmq.HeaderCorrelationID] = corr
	}
	if len(headers) == 0 {
		return nil
	}
	// Marshalling a map[string]string cannot fail.
	b, _ := json.Marshal(headers)
	return b
}

func (r *postgresCartRepo) Save(ctx context.Context, cart *domain.Cart, events []domain.OutboxEvent) error {
	dao := toDAOCart(cart)
	outboxDAOs := toDAOOutbox(events, outboxHeaders(ctx))

	return r.WithUser(ctx, func(tx *gorm.DB) error {
		// UPSERT Strategy using Clauses to ensure Parent exists before Children
		// 1. Save Parent (Cart)
		if err := tx.Clauses(clause.OnConflict{
			UpdateAll: true,
		}).Omit("Items").Create(dao).Error; err != nil {
			return err
		}

		// 2. Save Items
		// Strategy: Delete all existing items and re-insert (easiest for full replace)
		// Or Upsert items. Given we append in UseCase, full replace is safer to sync state.
		if err := tx.Delete(&CartItemTable{}, "cart_id = ?", dao.ID).Error; err != nil {
			return err
		}

		if len(dao.Items) > 0 {
			if err := tx.Create(&dao.Items).Error; err != nil {
				return err
			}
		}

		// 3. Save Events
		if len(outboxDAOs) > 0 {
			if err := tx.Create(&outboxDAOs).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *postgresCartRepo) UpsertPrice(ctx context.Context, price *domain.ProductPrice) error {
	dao := toDAOPrice(price)
	return r.WithUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&dao).Error
	})
}

func (r *postgresCartRepo) GetPrice(ctx context.Context, offeringID string) (*domain.ProductPrice, error) {
	var dao ProductPriceTable
	err := r.db.WithContext(ctx).First(&dao, "id = ?", offeringID).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainPrice(&dao), nil
}
