// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/service-inventory/internal/core/domain"
	"tmf/services/service-inventory/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("service-inventory")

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
// services under a tombstone owner. The lock is released at commit. It is always taken before the
// product order locks, and the erase takes no other, so the two orders cannot deadlock.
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
// 4.6): the customer's services get a tombstone owner id (the same one for all of them, fresh per
// call) and are otherwise kept, whatever their state, because the network resource they describe
// still exists; then the audit rows are redacted (after the data change, because the audit trigger
// copies the old row on UPDATE, 4.8) and the ledger gets the customer. cancelled_product_orders and
// terminated_service_items hold order ids only, and the service has no outbox, so there is nothing
// else to erase or scrub (4.9).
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
		upd := tx.Model(&ServiceTable{}).Where("customer_id = ?", customerID).Update("customer_id", tombstone)
		if upd.Error != nil {
			return upd.Error
		}
		res.Services = upd.RowsAffected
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

func toDomain(row ServiceTable) domain.Service {
	return domain.Service{
		ID: row.ID, ServiceOrderID: row.ServiceOrderID, ServiceOrderItemID: row.ServiceOrderItemID,
		ProductOrderID: row.ProductOrderID, SagaID: row.SagaID, CustomerID: row.CustomerID,
		SpecificationID: row.SpecificationID, State: row.State, CreatedAt: row.CreatedAt.UTC(),
	}
}

// CreateServices inserts the services in one transaction whose first statement sets
// app.current_user, so the audit trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md
// s.5). The unique (service_order_id, service_order_item_id) makes a redelivery a no-op.
func (r *postgresRepo) CreateServices(ctx context.Context, services []domain.Service) error {
	if len(services) == 0 {
		return nil
	}
	rows := make([]ServiceTable, len(services))
	for i, s := range services {
		rows[i] = ServiceTable{
			ID: s.ID, ServiceOrderID: s.ServiceOrderID, ServiceOrderItemID: s.ServiceOrderItemID,
			ProductOrderID: s.ProductOrderID, SagaID: s.SagaID, CustomerID: s.CustomerID,
			SpecificationID: s.SpecificationID, State: s.State, CreatedAt: s.CreatedAt, UpdatedAt: s.CreatedAt,
		}
	}
	user := audituser.FromContext(ctx, systemUser)
	orderIDs := productOrderIDs(services)
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		// A creation that arrives after the customer's erase (evt.service.order.state.changed
		// redelivered, or published before the delete was processed) must not bring the id back: the
		// services are kept, as the operational record of the network resource, under a tombstone
		// owner (4.5).
		if owner := services[0].CustomerID; owner != "" {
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
		if err := lockProductOrders(tx, orderIDs); err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "service_order_id"}, {Name: "service_order_item_id"}},
			DoNothing: true,
		}).Create(&rows).Error; err != nil {
			return err
		}
		if len(orderIDs) == 0 {
			return nil
		}
		// A cancel or a termination that overtook this event is remembered: its services are born terminated.
		return tx.Exec(`UPDATE services SET state = ?, updated_at = ? WHERE state <> ? AND product_order_id IN ? AND (
			product_order_id IN (SELECT product_order_id FROM cancelled_product_orders WHERE product_order_id IN ?)
			OR (product_order_id, service_order_item_id) IN (SELECT product_order_id, service_order_item_id FROM terminated_service_items WHERE product_order_id IN ?))`,
			domain.StateTerminated, services[0].CreatedAt.UTC(), domain.StateTerminated, orderIDs, orderIDs, orderIDs).Error
	})
	if err != nil {
		return fmt.Errorf("db create services failed: %w", err)
	}
	return nil
}

// productOrderIDs returns the distinct product order ids of the services, sorted: the order the
// advisory locks are taken in, so two writers cannot deadlock. A service of no product order
// (a service order created over REST) is no cancel's business and is left out.
func productOrderIDs(services []domain.Service) []string {
	ids := make([]string, 0, len(services))
	for _, s := range services {
		if s.ProductOrderID != "" && !slices.Contains(ids, s.ProductOrderID) {
			ids = append(ids, s.ProductOrderID)
		}
	}
	slices.Sort(ids)
	return ids
}

// lockProductOrders takes a transaction-scoped advisory lock per product order id, serialising the
// creation of an order's services with its cancel: without it, the two transactions could each
// miss the other's uncommitted row and leave an active service for a cancelled order.
func lockProductOrders(tx *gorm.DB, ids []string) error {
	for _, id := range ids {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", "service-inventory:"+id).Error; err != nil {
			return err
		}
	}
	return nil
}

// TerminateForProductOrder records the cancel and terminates the order's services in one
// transaction, audited like the creation. The conditional update makes a redelivery a no-op.
func (r *postgresRepo) TerminateForProductOrder(ctx context.Context, productOrderID string, at time.Time) (int, error) {
	user := audituser.FromContext(ctx, systemUser)
	var terminated int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		if err := lockProductOrders(tx, []string{productOrderID}); err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO cancelled_product_orders (product_order_id, cancelled_at) VALUES (?, ?) ON CONFLICT DO NOTHING",
			productOrderID, at.UTC()).Error; err != nil {
			return err
		}
		res := tx.Exec("UPDATE services SET state = ?, updated_at = ? WHERE product_order_id = ? AND state <> ?",
			domain.StateTerminated, at.UTC(), productOrderID, domain.StateTerminated)
		terminated = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return 0, fmt.Errorf("db terminate services failed: %w", err)
	}
	return int(terminated), nil
}

// TerminateServices records the terminations and terminates the services in one transaction, audited
// like the creation, under the advisory lock of each product order (so it takes turns with the
// creation of the services and with a cancel). The conditional update makes a redelivery a no-op.
func (r *postgresRepo) TerminateServices(ctx context.Context, targets []domain.Target, at time.Time) (int, error) {
	user := audituser.FromContext(ctx, systemUser)
	orderIDs := make([]string, 0, len(targets))
	for _, t := range targets {
		if !slices.Contains(orderIDs, t.ProductOrderID) {
			orderIDs = append(orderIDs, t.ProductOrderID)
		}
	}
	slices.Sort(orderIDs)
	var terminated int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		if err := lockProductOrders(tx, orderIDs); err != nil {
			return err
		}
		for _, t := range targets {
			if err := tx.Exec(`INSERT INTO terminated_service_items (product_order_id, service_order_item_id, terminated_at)
				VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, t.ProductOrderID, t.ServiceOrderItemID, at.UTC()).Error; err != nil {
				return err
			}
			res := tx.Exec("UPDATE services SET state = ?, updated_at = ? WHERE product_order_id = ? AND service_order_item_id = ? AND state <> ?",
				domain.StateTerminated, at.UTC(), t.ProductOrderID, t.ServiceOrderItemID, domain.StateTerminated)
			if res.Error != nil {
				return res.Error
			}
			terminated += res.RowsAffected
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("db terminate services failed: %w", err)
	}
	return int(terminated), nil
}

func (r *postgresRepo) GetService(ctx context.Context, id string) (domain.Service, error) {
	var row ServiceTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Service{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Service{}, fmt.Errorf("db get service failed: %w", err)
	}
	return toDomain(row), nil
}

func (r *postgresRepo) ListServices(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Service, int, error) {
	filtered := r.db.WithContext(ctx).Model(&ServiceTable{})
	if f.CustomerID != "" {
		filtered = filtered.Where("customer_id = ?", f.CustomerID)
	}
	if f.State != "" {
		filtered = filtered.Where("state = ?", f.State)
	}
	// Session makes filtered safe to run twice: Count must not leak its SELECT into the page query.
	filtered = filtered.Session(&gorm.Session{})
	var total int64
	if err := filtered.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("db count services failed: %w", err)
	}
	var rows []ServiceTable
	if err := filtered.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("db list services failed: %w", err)
	}
	services := make([]domain.Service, len(rows))
	for i, row := range rows {
		services[i] = toDomain(row)
	}
	return services, int(total), nil
}
