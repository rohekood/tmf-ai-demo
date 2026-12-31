// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user (every replica write: a
// catalog or customer event has none).
var systemUser = audituser.SystemUser("pricing")

type postgresRepo struct{ db *gorm.DB }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB) ports.Repository { return &postgresRepo{db: db} }

// withUser runs fn in a transaction whose first statement sets app.current_user, so the audit
// trigger attributes the writes to the acting user (docs/architecture/POSTGRES_STANDARDS.md s.5).
func (r *postgresRepo) withUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// newerThan restricts a conflict update to an incoming row whose source timestamp is strictly
// newer than the stored one: an older event is ignored and a redelivery (equal timestamp) is a
// no-op.
func newerThan(table string) clause.Where {
	return clause.Where{Exprs: []clause.Expression{
		clause.Expr{SQL: table + ".source_updated_at < EXCLUDED.source_updated_at"},
	}}
}

func (r *postgresRepo) UpsertPrice(ctx context.Context, price domain.ListPrice) error {
	row := PriceLookupTable{ID: price.OfferingID, Amount: price.Amount, Currency: price.Currency, TaxCategory: price.TaxCategory, SourceUpdatedAt: price.UpdatedAt, Active: true}
	if fee := price.OneTime; fee != nil {
		row.OneTimeAmount, row.OneTimeCurrency, row.OneTimeTaxCategory = &fee.Amount, &fee.Currency, fee.TaxCategory
	}
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"amount", "currency", "tax_category", "one_time_amount", "one_time_currency", "one_time_tax_category", "updated_at", "source_updated_at", "active"}),
			Where:     newerThan("price_lookup"),
		}).Create(&row).Error
	})
}

// noCurrency is ISO 4217's "no currency" code, stored on a tombstone that never had a price.
const noCurrency = "XXX"

func (r *postgresRepo) RemovePrice(ctx context.Context, offeringID string, at time.Time) error {
	// An offering never replicated gets a tombstone too, so an older update arriving after its
	// delete cannot create the price.
	row := PriceLookupTable{ID: offeringID, Currency: noCurrency, SourceUpdatedAt: at, Active: false}
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"updated_at", "source_updated_at", "active"}),
			Where:     newerThan("price_lookup"),
		}).Create(&row).Error
	})
}

func (r *postgresRepo) GetPrices(ctx context.Context, offeringIDs []string) (map[string]domain.ListPrice, error) {
	var rows []PriceLookupTable
	if err := r.db.WithContext(ctx).Where("id IN ? AND active", offeringIDs).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db get prices failed: %w", err)
	}
	prices := make(map[string]domain.ListPrice, len(rows))
	for _, row := range rows {
		price := domain.ListPrice{OfferingID: row.ID, Amount: row.Amount, Currency: row.Currency, TaxCategory: row.TaxCategory}
		if row.OneTimeAmount != nil && row.OneTimeCurrency != nil {
			price.OneTime = &domain.OneTimeFee{Amount: *row.OneTimeAmount, Currency: *row.OneTimeCurrency, TaxCategory: row.OneTimeTaxCategory}
		}
		prices[row.ID] = price
	}
	return prices, nil
}

// usagePriceJSON is the stored form of a usage price (the shape documented in migration 000008).
type usagePriceJSON struct {
	UsageType   string `json:"usageType"`
	UnitAmount  string `json:"unitAmount"`
	Currency    string `json:"currency"`
	TaxCategory string `json:"taxCategory"`
}

func (r *postgresRepo) UpsertUsagePrices(ctx context.Context, offeringID string, prices []domain.UsagePrice, at time.Time) error {
	stored := make([]usagePriceJSON, len(prices))
	for i, p := range prices {
		stored[i] = usagePriceJSON(p)
	}
	// Marshalling a slice of structs of strings cannot fail.
	raw, _ := json.Marshal(stored)
	row := UsagePricesTable{OfferingID: offeringID, Prices: raw, SourceUpdatedAt: at, Active: true}
	return r.writeUsagePrices(ctx, row)
}

func (r *postgresRepo) RemoveUsagePrices(ctx context.Context, offeringID string, at time.Time) error {
	// An offering never replicated gets a tombstone too, so an older update arriving after its
	// delete cannot create the prices.
	return r.writeUsagePrices(ctx, UsagePricesTable{OfferingID: offeringID, Prices: []byte("[]"), SourceUpdatedAt: at, Active: false})
}

func (r *postgresRepo) writeUsagePrices(ctx context.Context, row UsagePricesTable) error {
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "offering_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"prices", "updated_at", "source_updated_at", "active"}),
			Where:     newerThan("usage_prices"),
		}).Create(&row).Error
	})
}

func (r *postgresRepo) GetUsagePrice(ctx context.Context, offeringID, usageType string) (domain.UsagePrice, bool, error) {
	var row UsagePricesTable
	err := r.db.WithContext(ctx).Where("offering_id = ? AND active", offeringID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.UsagePrice{}, false, nil
	}
	if err != nil {
		return domain.UsagePrice{}, false, fmt.Errorf("db get usage prices failed: %w", err)
	}
	var stored []usagePriceJSON
	if err := json.Unmarshal(row.Prices, &stored); err != nil {
		return domain.UsagePrice{}, false, fmt.Errorf("offering %s has unreadable usage prices: %w", offeringID, err)
	}
	for _, p := range stored {
		if p.UsageType == usageType {
			return domain.UsagePrice(p), true, nil
		}
	}
	return domain.UsagePrice{}, false, nil
}

func (r *postgresRepo) UpsertCustomerTier(ctx context.Context, customerID, tier string, at time.Time) error {
	row := CustomerTierTable{ID: customerID, Tier: tier, SourceUpdatedAt: at}
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"tier", "updated_at", "source_updated_at"}),
			Where:     newerThan("customer_tiers"),
		}).Create(&row).Error
	})
}

func (r *postgresRepo) GetCustomerTier(ctx context.Context, customerID string) (string, bool, error) {
	var row CustomerTierTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", customerID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("db get customer tier failed: %w", err)
	}
	return row.Tier, true, nil
}

// nullTime stores a zero time as NULL (an open bound).
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func (r *postgresRepo) UpsertCampaign(ctx context.Context, c domain.Campaign) error {
	// Marshalling a slice of strings cannot fail.
	ids, _ := json.Marshal(append([]string{}, c.OfferingIDs...))
	row := CampaignTable{ID: c.ID, Name: c.Name, Percent: c.Percent, OfferingIDs: ids,
		ValidFrom: nullTime(c.ValidFrom), ValidTo: nullTime(c.ValidTo), SourceUpdatedAt: c.UpdatedAt, Active: true}
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"name", "percent", "offering_ids", "valid_from", "valid_to",
				"updated_at", "source_updated_at", "active"}),
			Where: newerThan("campaigns"),
		}).Create(&row).Error
	})
}

func (r *postgresRepo) RemoveCampaign(ctx context.Context, campaignID string, at time.Time) error {
	// A campaign never replicated gets a tombstone too, so an older update arriving after its
	// delete cannot create it.
	row := CampaignTable{ID: campaignID, OfferingIDs: []byte("[]"), SourceUpdatedAt: at, Active: false}
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"updated_at", "source_updated_at", "active"}),
			Where:     newerThan("campaigns"),
		}).Create(&row).Error
	})
}

func (r *postgresRepo) GetCampaigns(ctx context.Context) ([]domain.Campaign, error) {
	var rows []CampaignTable
	if err := r.db.WithContext(ctx).Where("active").Order("id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db get campaigns failed: %w", err)
	}
	campaigns := make([]domain.Campaign, 0, len(rows))
	for _, row := range rows {
		var ids []string
		if err := json.Unmarshal(row.OfferingIDs, &ids); err != nil {
			return nil, fmt.Errorf("campaign %s has unreadable offering ids: %w", row.ID, err)
		}
		c := domain.Campaign{ID: row.ID, Name: row.Name, Percent: row.Percent, OfferingIDs: ids}
		if row.ValidFrom != nil {
			c.ValidFrom = row.ValidFrom.UTC()
		}
		if row.ValidTo != nil {
			c.ValidTo = row.ValidTo.UTC()
		}
		campaigns = append(campaigns, c)
	}
	return campaigns, nil
}

// pendingItem is the stored form of a cart item.
type pendingItem struct {
	ID         string `json:"id"`
	OfferingID string `json:"offeringId"`
	Quantity   int    `json:"quantity"`
}

func (r *postgresRepo) SavePendingCart(ctx context.Context, cart domain.CartSession) error {
	items := make([]pendingItem, len(cart.Items))
	for i, it := range cart.Items {
		items[i] = pendingItem{ID: it.ID, OfferingID: it.OfferingID, Quantity: it.Quantity}
	}
	// Marshalling plain structs of strings and numbers cannot fail.
	raw, _ := json.Marshal(items)
	row := PendingCartTable{CartID: cart.CartID, CustomerID: cart.CustomerID, Version: cart.Version, Items: raw}
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "cart_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"customer_id", "version", "items", "updated_at"}),
			// An older or repeated version never replaces a newer one.
			Where: clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "pending_carts.version < EXCLUDED.version"}}},
		}).Create(&row).Error
	})
}

func (r *postgresRepo) DeletePendingCart(ctx context.Context, cartID string, version int) error {
	return r.withUser(ctx, func(tx *gorm.DB) error {
		return tx.Where("cart_id = ? AND version <= ?", cartID, version).Delete(&PendingCartTable{}).Error
	})
}

func (r *postgresRepo) PrunePendingCarts(ctx context.Context, before time.Time) (int64, error) {
	var removed int64
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		res := tx.Where("updated_at < ?", before).Delete(&PendingCartTable{})
		removed = res.RowsAffected
		return res.Error
	})
	return removed, err
}

func (r *postgresRepo) PendingCartsOfCustomer(ctx context.Context, customerID string) ([]domain.CartSession, error) {
	return r.pendingCarts(r.db.WithContext(ctx).Where("customer_id = ?", customerID))
}

func (r *postgresRepo) PendingCartsWithOfferings(ctx context.Context, offeringIDs []string) ([]domain.CartSession, error) {
	return r.pendingCarts(r.db.WithContext(ctx).Where(
		"EXISTS (SELECT 1 FROM jsonb_array_elements(items) e WHERE e->>'offeringId' IN ?)", offeringIDs))
}

func (r *postgresRepo) pendingCarts(q *gorm.DB) ([]domain.CartSession, error) {
	var rows []PendingCartTable
	if err := q.Order("updated_at, cart_id").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db get pending carts failed: %w", err)
	}
	carts := make([]domain.CartSession, 0, len(rows))
	for _, row := range rows {
		var items []pendingItem
		if err := json.Unmarshal(row.Items, &items); err != nil {
			return nil, fmt.Errorf("pending cart %s has unreadable items: %w", row.CartID, err)
		}
		cart := domain.CartSession{CartID: row.CartID, CustomerID: row.CustomerID, Version: row.Version}
		for _, it := range items {
			cart.Items = append(cart.Items, domain.CartItem{ID: it.ID, OfferingID: it.OfferingID, Quantity: it.Quantity})
		}
		carts = append(carts, cart)
	}
	return carts, nil
}

func (r *postgresRepo) SaveEvents(ctx context.Context, events []domain.OutboxEvent) error {
	headers := outboxHeaders(ctx)
	rows := make([]OutboxTable, len(events))
	for i, e := range events {
		rows[i] = OutboxTable{ID: e.ID, Topic: e.Topic, Payload: e.Payload, Status: e.Status, CreatedAt: e.CreatedAt, Headers: headers}
	}
	return r.withUser(ctx, func(tx *gorm.DB) error { return tx.Create(&rows).Error })
}

// outboxHeaders returns the headers stored on the outbox rows SaveEvents writes, per the GAP-012
// contract (docs/design/01_architecture_eda.md s.4.2): a JSON object with the keys user,
// X-User-ID (the acting user) and X-Correlation-ID (of the message being handled). The
// Authorization bearer token is never stored, because the row sits at rest in the database; the
// relay re-attaches only these keys. nil when ctx holds none.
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
