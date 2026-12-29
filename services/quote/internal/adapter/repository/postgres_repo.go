// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/quote/internal/core/domain"
	"tmf/services/quote/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("quote")

type postgresRepo struct {
	db *gorm.DB
	// keys derive the customer_ref the tombstone ledger is keyed by; nil: no ledger check (the
	// service always sets it, see WithErasureKeys).
	keys *erasure.Keys
}

// Option configures the repository.
type Option func(*postgresRepo)

// WithErasureKeys makes every write that could recreate a customer's data check the tombstone ledger
// first (docs/architecture/PERSONAL_DATA.md s.4.5): a priced cart of an erased customer is dropped
// and a quote for one is refused.
func WithErasureKeys(keys *erasure.Keys) Option { return func(r *postgresRepo) { r.keys = keys } }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB, opts ...Option) ports.Repository {
	r := &postgresRepo{db: db}
	for _, o := range opts {
		o(r)
	}
	return r
}

// encodeItems cannot fail: domain.Item holds only strings and numbers (a NaN price is the one
// failure and is rejected by the caller's JSON decoding, which cannot produce it).
func encodeItems(items []domain.Item) []byte {
	if items == nil {
		items = []domain.Item{}
	}
	b, _ := json.Marshal(items)
	return b
}

// encodeOneTime is nil (SQL NULL) for a cart without a fee. It cannot fail: OneTimeTotal holds only
// numbers.
func encodeOneTime(t *domain.OneTimeTotal) []byte {
	if t == nil {
		return nil
	}
	b, _ := json.Marshal(t)
	return b
}

func decodeOneTime(raw []byte) (*domain.OneTimeTotal, error) {
	if raw == nil {
		return nil, nil
	}
	var t domain.OneTimeTotal
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("decode stored one-time total: %w", err)
	}
	return &t, nil
}

func decodeItems(raw []byte) ([]domain.Item, error) {
	var items []domain.Item
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode stored items: %w", err)
	}
	return items, nil
}

func (r *postgresRepo) UpsertPricedCart(ctx context.Context, c domain.PricedCart) error {
	row := PricedCartTable{
		CartID: c.CartID, CustomerID: c.CustomerID, Version: c.Version, Items: encodeItems(c.Items),
		NetAmount: c.Totals.Net, TaxAmount: c.Totals.Tax, GrossAmount: c.Totals.Gross,
		TaxRate: c.Totals.TaxRate, Currency: c.Totals.Currency, OneTime: encodeOneTime(c.Totals.OneTime),
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// A priced cart of an erased customer is dropped, not stored: the erase deleted the
		// customer's carts and this one would bring the customer's id back (a late or redelivered
		// event). The check holds the customer's lock, so it cannot race the erase.
		erased, err := r.erased(tx, c.CustomerID)
		if err != nil || erased {
			return err
		}
		// A row is replaced only by the same or a newer version: a redelivered older event is a no-op.
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "cart_id"}},
			Where:   clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "priced_carts.version <= excluded.version"}}},
			DoUpdates: clause.AssignmentColumns([]string{
				"customer_id", "version", "items", "net_amount", "tax_amount", "gross_amount",
				"tax_rate", "currency", "one_time", "updated_at",
			}),
		}).Create(&row).Error
	})
	if err != nil {
		return fmt.Errorf("db upsert priced cart failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetPricedCart(ctx context.Context, cartID string) (domain.PricedCart, error) {
	// Find, not First: a cart that was never priced is an expected answer, which First would
	// also log as a gorm "record not found" error.
	var rows []PricedCartTable
	if err := r.db.WithContext(ctx).Limit(1).Find(&rows, "cart_id = ?", cartID).Error; err != nil {
		return domain.PricedCart{}, fmt.Errorf("db get priced cart failed: %w", err)
	}
	if len(rows) == 0 {
		return domain.PricedCart{}, fmt.Errorf("%w: %s", domain.ErrCartNotPriced, cartID)
	}
	row := rows[0]
	items, err := decodeItems(row.Items)
	if err != nil {
		return domain.PricedCart{}, err
	}
	oneTime, err := decodeOneTime(row.OneTime)
	if err != nil {
		return domain.PricedCart{}, err
	}
	return domain.PricedCart{
		CartID: row.CartID, CustomerID: row.CustomerID, Version: row.Version, Items: items,
		Totals: domain.Totals{Net: row.NetAmount, Tax: row.TaxAmount, Gross: row.GrossAmount, TaxRate: row.TaxRate, Currency: row.Currency, OneTime: oneTime},
	}, nil
}

func toDomain(row QuoteTable) (domain.Quote, error) {
	items, err := decodeItems(row.Items)
	if err != nil {
		return domain.Quote{}, err
	}
	oneTime, err := decodeOneTime(row.OneTime)
	if err != nil {
		return domain.Quote{}, err
	}
	q := domain.Quote{
		ID: row.ID, CartID: row.CartID, CartVersion: row.CartVersion, CustomerID: row.CustomerID,
		State: row.State, Items: items,
		Totals:    domain.Totals{Net: row.NetAmount, Tax: row.TaxAmount, Gross: row.GrossAmount, TaxRate: row.TaxRate, Currency: row.Currency, OneTime: oneTime},
		CreatedAt: row.CreatedAt.UTC(), ValidUntil: row.ValidUntil.UTC(),
	}
	if row.AcceptedAt != nil {
		at := row.AcceptedAt.UTC()
		q.AcceptedAt = &at
	}
	return q, nil
}

// inAuditedTx runs fn in a transaction whose first statement sets app.current_user, so the audit
// trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func (r *postgresRepo) inAuditedTx(ctx context.Context, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// quietForQuote runs the rest of the transaction as the system when the quote belongs to an erased
// customer (see quiet). The customer link is read under the row lock, as the erase locks the rows it
// anonymises, so a change that races an erase waits for it and then sees the tombstone.
func (r *postgresRepo) quietForQuote(tx *gorm.DB, id string) error {
	var customer string
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Model(&QuoteTable{}).Select("customer_id").Where("id = ?", id).Limit(1).Scan(&customer).Error; err != nil {
		return err
	}
	return quiet(tx, customer)
}

func (r *postgresRepo) CreateQuote(ctx context.Context, q domain.Quote) error {
	row := QuoteTable{
		ID: q.ID, CartID: q.CartID, CartVersion: q.CartVersion, CustomerID: q.CustomerID, State: q.State,
		Items: encodeItems(q.Items), NetAmount: q.Totals.Net, TaxAmount: q.Totals.Tax, GrossAmount: q.Totals.Gross,
		TaxRate: q.Totals.TaxRate, Currency: q.Totals.Currency, OneTime: encodeOneTime(q.Totals.OneTime), ValidUntil: q.ValidUntil,
		AcceptedAt: q.AcceptedAt, CreatedAt: q.CreatedAt, UpdatedAt: q.CreatedAt,
	}
	err := r.inAuditedTx(ctx, func(tx *gorm.DB) error {
		// A quote is not a legal record until it is accepted, so none is created for an erased
		// customer (the priced cart it comes from was deleted by the erase). Nothing is written
		// before the refusal, and the refusal names no customer.
		erased, err := r.erased(tx, q.CustomerID)
		if err != nil {
			return err
		}
		if erased {
			return fmt.Errorf("%w: the customer was erased", domain.ErrCartNotPriced)
		}
		return tx.Create(&row).Error
	})
	if errors.Is(err, domain.ErrCartNotPriced) {
		return err
	}
	if err != nil {
		return fmt.Errorf("db create quote failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetQuote(ctx context.Context, id string) (domain.Quote, error) {
	var rows []QuoteTable
	if err := r.db.WithContext(ctx).Limit(1).Find(&rows, "id = ?", id).Error; err != nil {
		return domain.Quote{}, fmt.Errorf("db get quote failed: %w", err)
	}
	if len(rows) == 0 {
		return domain.Quote{}, domain.ErrNotFound
	}
	return toDomain(rows[0])
}

func (r *postgresRepo) ListQuotes(ctx context.Context, customerID string, offset, limit int) ([]domain.Quote, error) {
	q := r.db.WithContext(ctx).Order("created_at DESC, id").Offset(offset).Limit(limit)
	if customerID != "" {
		q = q.Where("customer_id = ?", customerID)
	}
	var rows []QuoteTable
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list quotes failed: %w", err)
	}
	quotes := make([]domain.Quote, len(rows))
	for i, row := range rows {
		dq, err := toDomain(row)
		if err != nil {
			return nil, err
		}
		quotes[i] = dq
	}
	return quotes, nil
}

func (r *postgresRepo) MarkAccepted(ctx context.Context, id string, at time.Time, accepted func(domain.Quote) domain.OutboxEvent) error {
	err := r.inAuditedTx(ctx, func(tx *gorm.DB) error {
		if err := r.quietForQuote(tx, id); err != nil {
			return err
		}
		res := tx.Model(&QuoteTable{}).Where("id = ? AND state = ?", id, domain.StateApproved).
			Updates(map[string]any{"state": domain.StateAccepted, "accepted_at": at, "updated_at": at})
		if res.Error != nil {
			return res.Error
		}
		// A concurrent or repeated accept changed nothing and queues nothing: only the winner
		// publishes evt.quote.accepted.
		if res.RowsAffected == 0 {
			return nil
		}
		var row QuoteTable
		if err := tx.First(&row, "id = ?", id).Error; err != nil {
			return err
		}
		q, err := toDomain(row)
		if err != nil {
			return err
		}
		evt := accepted(q)
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
		}).Error
	})
	if err != nil {
		return fmt.Errorf("db accept quote failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) MarkClosed(ctx context.Context, id, state string, at time.Time) error {
	err := r.inAuditedTx(ctx, func(tx *gorm.DB) error {
		if err := r.quietForQuote(tx, id); err != nil {
			return err
		}
		return tx.Model(&QuoteTable{}).Where("id = ? AND state = ?", id, domain.StateApproved).
			Updates(map[string]any{"state": state, "updated_at": at}).Error
	})
	if err != nil {
		return fmt.Errorf("db close quote failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Where("status = ? AND created_at < ?", domain.OutboxStatusPublished, before).Delete(&OutboxTable{})
	if res.Error != nil {
		return 0, fmt.Errorf("db prune outbox failed: %w", res.Error)
	}
	return res.RowsAffected, nil
}

func (r *postgresRepo) UpsertCartVersion(ctx context.Context, cartID string, version int) error {
	row := CartVersionTable{CartID: cartID, Version: version}
	err := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "cart_id"}},
		Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "cart_versions.version <= excluded.version"}}},
		DoUpdates: clause.AssignmentColumns([]string{"version", "updated_at"}),
	}).Create(&row).Error
	if err != nil {
		return fmt.Errorf("db upsert cart version failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) LatestCartVersion(ctx context.Context, cartID string) (int, error) {
	var rows []CartVersionTable
	if err := r.db.WithContext(ctx).Limit(1).Find(&rows, "cart_id = ?", cartID).Error; err != nil {
		return 0, fmt.Errorf("db get cart version failed: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rows[0].Version, nil
}

func (r *postgresRepo) PruneCartReplicas(ctx context.Context, before time.Time) (int64, error) {
	var removed int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, model := range []any{&PricedCartTable{}, &CartVersionTable{}} {
			res := tx.Where("updated_at < ?", before).Delete(model)
			if res.Error != nil {
				return res.Error
			}
			removed += res.RowsAffected
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("db prune cart replicas failed: %w", err)
	}
	return removed, nil
}
