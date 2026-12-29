// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("product-inventory")

type postgresRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// NewRepository returns the PostgreSQL repository. keys turn a customer id into the customer_ref of
// the tombstone ledger (docs/architecture/PERSONAL_DATA.md 4.5).
func NewRepository(db *gorm.DB, keys *erasure.Keys) ports.Repository {
	return &postgresRepo{db: db, keys: keys}
}

// lockCustomer serialises, for the transaction, everything that writes the data of one customer
// against that customer's erase: the erase takes the same lock before it writes the ledger, so a
// creation either commits first (and the erase anonymises it) or sees the ledger and stores the
// product under a tombstone owner. The lock is released at commit.
func lockCustomer(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// actAsSystem attributes the statements that follow, in the transaction, to the system user. It is
// called before the first write of a transaction that touches an erased customer's data, so the
// audit trigger never records the id of the user behind the event (which may be the customer).
func actAsSystem(tx *gorm.DB) error {
	return tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error
}

// customerErased reports whether the ledger holds the customer (4.5).
func customerErased(tx *gorm.DB, ref string) (bool, error) {
	var erased bool
	err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&erased).Error
	return erased, err
}

// EraseCustomer is the whole erase of one customer in one transaction (PERSONAL_DATA.md 4.3 and
// 4.6): the products get a tombstone owner id (the same one for all of them, fresh per call), then
// the audit rows are redacted (after the data change, because the audit trigger copies the old row
// on UPDATE, 4.8) and the ledger gets the customer. The service has no outbox, so there is
// nothing to scrub (4.9).
func (r *postgresRepo) EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error) {
	ref := r.keys.CustomerRef(customerID)
	tombstone := erasure.NewTombstoneID()
	var res domain.ErasureResult
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The erase is always audited as the system, never as the context user: a self-service
		// deletion carries the customer's own id, which the UPDATE's audit rows must not record.
		if err := actAsSystem(tx); err != nil {
			return err
		}
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		upd := tx.Model(&ProductTable{}).Where("customer_id = ?", customerID).Update("customer_id", tombstone)
		if upd.Error != nil {
			return upd.Error
		}
		res.Products = upd.RowsAffected
		if err := tx.Raw(erasure.AuditRedactSQL, customerID, tombstone).Scan(&res.AuditRows).Error; err != nil {
			return err
		}
		return tx.Exec(erasure.LedgerInsertSQL, ref).Error
	})
	if err != nil {
		return domain.ErasureResult{}, fmt.Errorf("db erase customer failed: %w", err)
	}
	return res, nil
}

func toDomain(row ProductTable) domain.Product {
	p := domain.Product{
		ID: row.ID, OrderID: row.OrderID, OrderItemID: row.OrderItemID, SagaID: row.SagaID,
		CustomerID: row.CustomerID, OfferingID: row.OfferingID, Quantity: row.Quantity,
		Status: row.Status, CreatedAt: row.CreatedAt.UTC(),
	}
	if row.TerminationDate != nil {
		d := row.TerminationDate.UTC()
		p.TerminationDate = &d
	}
	return p
}

// CreateProducts inserts the products in one transaction whose first statement sets
// app.current_user, so the audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md
// s.5). The unique (order_id, order_item_id) makes a redelivery a no-op.
func (r *postgresRepo) CreateProducts(ctx context.Context, products []domain.Product) error {
	if len(products) == 0 {
		return nil
	}
	rows := make([]ProductTable, len(products))
	for i, p := range products {
		rows[i] = ProductTable{
			ID: p.ID, OrderID: p.OrderID, OrderItemID: p.OrderItemID, SagaID: p.SagaID,
			CustomerID: p.CustomerID, OfferingID: p.OfferingID, Quantity: p.Quantity,
			Status: p.Status, CreatedAt: p.CreatedAt, UpdatedAt: p.CreatedAt,
		}
	}
	user := audituser.FromContext(ctx, systemUser)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		// A creation that arrives after the customer's erase (evt.order.management.completed
		// redelivered, or published before the delete was processed) must not bring the id back:
		// the products are kept, as the retained order's record, under a tombstone owner (4.5).
		if owner := products[0].CustomerID; owner != "" {
			ref := r.keys.CustomerRef(owner)
			if err := lockCustomer(tx, ref); err != nil {
				return err
			}
			erased, err := customerErased(tx, ref)
			if err != nil {
				return err
			}
			if erased {
				if err := actAsSystem(tx); err != nil {
					return err
				}
				tombstone := erasure.NewTombstoneID()
				for i := range rows {
					rows[i].CustomerID = tombstone
				}
			}
		}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "order_id"}, {Name: "order_item_id"}},
			DoNothing: true,
		}).Create(&rows).Error
	})
	if err != nil {
		return fmt.Errorf("db create products failed: %w", err)
	}
	return nil
}

// TerminateProducts ends the products in one transaction (audited like the creation). Each row is
// locked, so two deliveries of one event, or two terminations of one product, take turns and the
// first date stands.
func (r *postgresRepo) TerminateProducts(ctx context.Context, customerID string, productIDs []string, at time.Time) error {
	user := audituser.FromContext(ctx, systemUser)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		// After the customer's erase the products carry tombstone owners, so the owner check
		// cannot match the event's customer id: an erased customer's products may still be ended
		// (they are anonymous), but only products that were anonymised by an erase.
		ref := r.keys.CustomerRef(customerID)
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		erased, err := customerErased(tx, ref)
		if err != nil {
			return err
		}
		if erased {
			if err := actAsSystem(tx); err != nil {
				return err
			}
		}
		for _, id := range productIDs {
			var row ProductTable
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", id).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return domain.ErrNotFound
			}
			if err != nil {
				return err
			}
			if row.CustomerID != customerID && (!erased || !erasure.IsTombstoneID(row.CustomerID)) {
				return fmt.Errorf("%w: product %s is not owned by the event's customer", domain.ErrInvalidEvent, id)
			}
			if row.Status == domain.StatusTerminated {
				continue
			}
			if err := tx.Model(&ProductTable{}).Where("id = ?", id).Updates(map[string]any{
				"status": domain.StatusTerminated, "termination_date": at.UTC(), "updated_at": at.UTC(),
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrInvalidEvent) {
		return err
	}
	if err != nil {
		return fmt.Errorf("db terminate products failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetProduct(ctx context.Context, id string) (domain.Product, error) {
	var row ProductTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Product{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Product{}, fmt.Errorf("db get product failed: %w", err)
	}
	return toDomain(row), nil
}

func (r *postgresRepo) ListProducts(ctx context.Context, customerID string, offset, limit int) ([]domain.Product, int, error) {
	filtered := r.db.WithContext(ctx).Model(&ProductTable{})
	if customerID != "" {
		filtered = filtered.Where("customer_id = ?", customerID)
	}
	// Session makes filtered safe to run twice: Count must not leak its SELECT into the page query.
	filtered = filtered.Session(&gorm.Session{})
	var total int64
	if err := filtered.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("db count products failed: %w", err)
	}
	var rows []ProductTable
	if err := filtered.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("db list products failed: %w", err)
	}
	products := make([]domain.Product, len(rows))
	for i, row := range rows {
		products[i] = toDomain(row)
	}
	return products, int(total), nil
}
