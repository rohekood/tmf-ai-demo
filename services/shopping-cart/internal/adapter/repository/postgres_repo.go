package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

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

// cartTxKey carries the transaction opened by WithCartLock, so Get and Save called from its
// callback run inside it.
type cartTxKey struct{}

// cartLocksKey carries the cart ids whose locks the WithCartLock transaction in ctx holds, in
// the order taken (always ascending, see ErrLockOrder).
type cartLocksKey struct{}

// ErrLockOrder is returned by a nested WithCartLock that would take the lock of a cart id lower
// than one the transaction already holds (and does not hold itself). Two commands locking the
// same carts in opposite orders deadlock (40P01), so the rule is enforced, not just documented:
// lock several carts in ascending cart id order. It is permanent: retrying the same code path
// fails the same way.
var ErrLockOrder = rabbitmq.Permanent(errors.New("cart locks must be taken in ascending cart id order"))

// conn returns the transaction WithCartLock put in ctx, else the plain connection.
func (r *postgresCartRepo) conn(ctx context.Context) *gorm.DB {
	if tx, ok := ctx.Value(cartTxKey{}).(*gorm.DB); ok {
		return tx
	}
	return r.db.WithContext(ctx)
}

// Advisory-lock key space: WithCartLock uses the single-key form
// pg_advisory_xact_lock(hashtextextended(cartId, 0)), unchanged since before it became
// re-entrant, so replicas of different versions lock the same key during a rolling deploy and
// no update is lost. Advisory locks share one database-wide key space, and the single-key
// (bigint) form is separate from the two-key (int, int) form. Any future advisory lock in the
// shopping-cart database must therefore use the two-key form (with its own first key), never
// the single-key form, so it cannot collide with a cart lock. Do not change this key scheme
// without taking both the old and the new lock for a release.

// WithCartLock runs fn in one transaction holding a per-cart lock, so a read-modify-write of
// the cart (Get then Save) cannot interleave with another command for the same cart, in this
// process or in another replica. The lock is pg_advisory_xact_lock(hashtextextended(cartId, 0)):
// unlike SELECT ... FOR UPDATE it also serialises the creation of a cart
// that has no row yet, and it is released at commit or rollback. hashtextextended is a 64-bit
// hash, so two cart ids that collide just serialise against each other: harmless extra waiting,
// never a wrong result. fn must pass the ctx it is
// given to Get and Save, which then join the transaction (and its app.current_user for the
// audit trigger).
//
// It is re-entrant: when ctx already carries a WithCartLock transaction, the nested call joins
// it instead of opening a second one (whose lock on the same cart would self-deadlock), and
// takes its own cart's lock inside it; a lock the session already holds is granted again at
// once. A command that locks several carts must do so in ascending cart id order to avoid
// deadlocks between replicas: a nested call for a cart not yet held whose id is lower than a
// held one fails with ErrLockOrder before touching the database.
func (r *postgresCartRepo) WithCartLock(ctx context.Context, cartID string, fn func(ctx context.Context) error) error {
	lock := func(tx *gorm.DB) error {
		return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", cartID).Error
	}
	if tx, ok := ctx.Value(cartTxKey{}).(*gorm.DB); ok {
		held, _ := ctx.Value(cartLocksKey{}).([]string)
		if !slices.Contains(held, cartID) {
			if len(held) > 0 && cartID < held[len(held)-1] {
				return ErrLockOrder
			}
			held = append(slices.Clone(held), cartID)
		}
		if err := lock(tx); err != nil {
			return err
		}
		return fn(context.WithValue(ctx, cartLocksKey{}, held))
	}
	return r.WithUser(ctx, func(tx *gorm.DB) error {
		if err := lock(tx); err != nil {
			return err
		}
		txCtx := context.WithValue(ctx, cartTxKey{}, tx)
		return fn(context.WithValue(txCtx, cartLocksKey{}, []string{cartID}))
	})
}

func (r *postgresCartRepo) Get(ctx context.Context, id string) (*domain.Cart, error) {
	var dao CartTable
	err := r.conn(ctx).Preload("Items").First(&dao, "id = ?", id).Error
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

	if tx, ok := ctx.Value(cartTxKey{}).(*gorm.DB); ok {
		return saveCart(tx, dao, outboxDAOs)
	}
	return r.WithUser(ctx, func(tx *gorm.DB) error {
		return saveCart(tx, dao, outboxDAOs)
	})
}

func saveCart(tx *gorm.DB, dao *CartTable, outboxDAOs []OutboxTable) error {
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
