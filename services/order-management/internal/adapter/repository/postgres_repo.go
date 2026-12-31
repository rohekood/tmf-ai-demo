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
	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("order-management")

type postgresRepo struct {
	db *gorm.DB
	// keys derive the customer_ref the tombstone ledger is keyed by; nil: no ledger check (the
	// service always sets it, see WithErasureKeys).
	keys *erasure.Keys
}

// Option configures the repository.
type Option func(*postgresRepo)

// WithErasureKeys makes every write that could recreate a customer's data check the tombstone ledger
// first (docs/architecture/PERSONAL_DATA.md s.4.5): an order that arrives for an erased customer is
// stored under a tombstone id of its own with an anonymised cart, and a termination for one is refused.
func WithErasureKeys(keys *erasure.Keys) Option { return func(r *postgresRepo) { r.keys = keys } }

// NewRepository returns the PostgreSQL repository.
func NewRepository(db *gorm.DB, opts ...Option) ports.Repository {
	r := &postgresRepo{db: db}
	for _, o := range opts {
		o(r)
	}
	return r
}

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

// quiet makes the rest of a transaction a write of the system: it switches the audit identity of
// the transaction to the service's system user and returns a ctx without the acting user, so the
// outbox headers carry none either. It is used for a write that touches an erased customer's order
// (a late create, a hold review, a fulfilment): the acting user there is the customer or was
// propagated from the customer's message, and no later erase delivery would scrub it, because the
// payload names only the tombstone (docs/architecture/PERSONAL_DATA.md s.4.5.3 and s.4.8). The
// correlation id stays. Only statements run after the call are attributed to the system user, so it
// is called before the first write of the transaction.
func quiet(ctx context.Context, tx *gorm.DB, anonymous bool) (context.Context, error) {
	if !anonymous {
		return ctx, nil
	}
	if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", systemUser).Error; err != nil {
		return ctx, err
	}
	return anonymousCtx(ctx), nil
}

// anonymousCtx returns ctx without the acting user, so the outbox headers built from it carry the
// correlation id only.
func anonymousCtx(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "")
	return context.WithValue(ctx, rabbitmq.ContextKeyUser, "")
}

func toDomain(row OrderTable) domain.ProductOrder {
	o := domain.ProductOrder{
		ID: row.ID, SagaID: row.SagaID, CartID: row.CartID, CustomerID: row.CustomerID,
		State: row.State, Kind: row.Kind, Cart: row.Cart, CreatedAt: row.CreatedAt.UTC(),
	}
	// The columns are set together (a CHECK constraint), so the state tells whether there is one.
	if row.FulfilmentState != nil {
		o.Fulfilment = &domain.Fulfilment{
			ServiceOrderID: *row.FulfilmentServiceOrderID, State: *row.FulfilmentState,
			At: row.FulfilmentAt.UTC(), NothingToFulfil: row.FulfilmentNothingToFulfil,
		}
		if row.FulfilmentReason != nil {
			o.Fulfilment.Reason = *row.FulfilmentReason
		}
	}
	if row.InstallationWorkOrderID != nil {
		o.Installation = &domain.Installation{WorkOrderID: *row.InstallationWorkOrderID, CompletedAt: row.InstallationCompletedAt.UTC()}
	}
	return o
}

func (r *postgresRepo) CreateOrder(ctx context.Context, order domain.ProductOrder, created func(domain.ProductOrder) domain.OutboxEvent) (domain.ProductOrder, error) {
	var stored OrderTable
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// A late create for an erased customer is still a legal record and the saga needs its reply,
		// so the order is kept, but under a tombstone id and without the personal part of the cart.
		erased, err := r.erased(tx, order.CustomerID)
		if err != nil {
			return err
		}
		if erased {
			tombstone := erasure.NewTombstoneID()
			order.CustomerID, order.Cart = tombstone, domain.AnonymiseCart(order.Cart, tombstone)
		}
		hctx, err := quiet(ctx, tx, erased)
		if err != nil {
			return err
		}
		row := OrderTable{
			ID: order.ID, SagaID: order.SagaID, CartID: order.CartID, CustomerID: order.CustomerID,
			State: order.State, Cart: order.Cart, CreatedAt: order.CreatedAt, UpdatedAt: order.CreatedAt,
		}
		// The unique saga_id makes the insert a no-op on a redelivery; the order that holds the
		// saga is read back either way, and the reply is queued for it in this transaction.
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "saga_id"}}, DoNothing: true}).Create(&row).Error; err != nil {
			return err
		}
		// The row lock serialises concurrent deliveries of one saga, so the check below cannot race
		// with another insert of the same reply.
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&stored, "saga_id = ?", order.SagaID).Error; err != nil {
			return err
		}
		evt := created(toDomain(stored))
		// A redelivery while the earlier reply still waits in the outbox adds nothing: that row will
		// be published anyway, which bounds outbox growth under redelivery storms. Once it is
		// published (a claimed row stays PENDING until the relay commits), a redelivery queues a new
		// reply, so a reply lost downstream is still repeated.
		//
		// Window: the relay publishes before it commits PUBLISHED, so a redelivery that reads the row
		// as PENDING in between is skipped although the broker already holds the reply. Nothing is
		// lost: the broker confirmed that reply, and if the relay's commit fails the row stays PENDING
		// and is published again. Only a reply lost after the broker took it waits for the next
		// redelivery, exactly as if no redelivery had happened in that instant.
		// idx_outbox_pending_saga serves this lookup.
		var waiting int64
		if err := tx.Model(&OutboxTable{}).
			Where("topic = ? AND status = ? AND payload->>'sagaId' = ?", evt.Topic, domain.OutboxStatusPending, stored.SagaID).
			Count(&waiting).Error; err != nil {
			return err
		}
		if waiting > 0 {
			return nil
		}
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(hctx),
		}).Error
	})
	if err != nil {
		return domain.ProductOrder{}, fmt.Errorf("db create order failed: %w", err)
	}
	return toDomain(stored), nil
}

// CreateTermination stores the termination order, the claim on each product it ends and the event
// built for it, in one transaction. Under a share lock it reads the order that sold each product and
// lets domain.CheckOriginal decide (a fulfilment that is not final refuses the termination), and the
// primary key of product_terminations refuses a product that another order already ends.
func (r *postgresRepo) CreateTermination(ctx context.Context, order domain.ProductOrder, products []domain.OwnedProduct, created func(domain.ProductOrder) domain.OutboxEvent) error {
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// Nothing is left of an erased customer to end: its products were erased with it.
		erased, err := r.erased(tx, order.CustomerID)
		if err != nil {
			return err
		}
		if erased {
			return fmt.Errorf("%w: the customer was erased", domain.ErrProductNotFound)
		}
		row := OrderTable{
			ID: order.ID, SagaID: order.SagaID, CustomerID: order.CustomerID, State: order.State, Kind: order.Kind,
			Cart: order.Cart, CreatedAt: order.CreatedAt, UpdatedAt: order.CreatedAt,
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		for _, p := range products {
			var original OrderTable
			found := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("id::text = ?", p.OrderID).Limit(1).Find(&original)
			if found.Error != nil {
				return found.Error
			}
			if err := domain.CheckOriginal(toDomain(original), found.RowsAffected > 0, p); err != nil {
				return err
			}
			claim := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&TerminationTable{ProductID: p.ID, OrderID: order.ID, CreatedAt: order.CreatedAt})
			if claim.Error != nil {
				return claim.Error
			}
			if claim.RowsAffected == 0 {
				return fmt.Errorf("%w: product %s is being terminated by another order", domain.ErrNotTerminable, p.ID)
			}
		}
		evt := created(order)
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(ctx),
		}).Error
	})
	if errors.Is(err, domain.ErrNotTerminable) || errors.Is(err, domain.ErrProductNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("db create termination failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) CancelOrder(ctx context.Context, orderID string, at time.Time, answer func(order domain.ProductOrder, result string) domain.OutboxEvent) error {
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// The customer link is read before the first write, so an order that was anonymised is
		// cancelled as the system (see quiet). The read takes the row lock (as the erase does when it
		// anonymises the order), so a cancel that races an erase waits for it and then sees the tombstone.
		var customer string
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Model(&OrderTable{}).Select("customer_id").Where("id = ?", orderID).Limit(1).Scan(&customer).Error; err != nil {
			return err
		}
		hctx, err := quiet(ctx, tx, erasure.IsTombstoneID(customer))
		if err != nil {
			return err
		}
		// One conditional UPDATE decides the outcome atomically, so two concurrent cancels of one
		// order cannot both answer "cancelled".
		// A rejected order is as final as a cancelled one: it is never moved to cancelled.
		upd := tx.Model(&OrderTable{}).Where("id = ? AND state NOT IN ?", orderID, []string{domain.StateCancelled, domain.StateRejected}).
			Updates(map[string]any{"state": domain.StateCancelled, "updated_at": at.UTC()})
		if upd.Error != nil {
			return upd.Error
		}
		// The order is read back (after the update, in this transaction) for its customer; Find
		// does not fail for a missing row.
		var row OrderTable
		found := tx.Where("id = ?", orderID).Limit(1).Find(&row)
		if found.Error != nil {
			return found.Error
		}
		result := domain.CancelResultCancelled
		if upd.RowsAffected == 0 {
			result = domain.CancelResultNotFound
			if found.RowsAffected > 0 {
				result = domain.CancelResultAlreadyCancelled
			}
		}
		evt := answer(toDomain(row), result)
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(hctx),
		}).Error
	})
	if err != nil {
		return fmt.Errorf("db cancel order failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) RequestCancel(ctx context.Context, orderID string, at time.Time, answer func(domain.ProductOrder, string) domain.OutboxEvent) (string, error) {
	var result string
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// The row lock takes turns with a completion, a fulfilment report and another cancel of the
		// order, so the rule reads the state and the fulfilment as they are when it decides.
		var row OrderTable
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", orderID).Error; err != nil {
			return err
		}
		hctx, err := quiet(ctx, tx, erasure.IsTombstoneID(row.CustomerID))
		if err != nil {
			return err
		}
		if result, err = domain.RequestCancel(toDomain(row)); err != nil {
			return err
		}
		if result == domain.CancelResultCancelled {
			if err := tx.Model(&OrderTable{}).Where("id = ?", orderID).
				Updates(map[string]any{"state": domain.StateCancelled, "updated_at": at.UTC()}).Error; err != nil {
				return err
			}
			row.State = domain.StateCancelled
		}
		evt := answer(toDomain(row), result)
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(hctx),
		}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", domain.ErrNotFound
	}
	if errors.Is(err, domain.ErrNotCancellable) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("db request cancel failed: %w", err)
	}
	return result, nil
}

func (r *postgresRepo) CompleteOrder(ctx context.Context, orderID string, at time.Time, completed func(domain.ProductOrder) domain.OutboxEvent) (string, error) {
	result := domain.CompleteResultCompleted
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// The row lock serialises concurrent deliveries of one saga status event, so only one
		// of them sees the order acknowledged and queues the event.
		var row OrderTable
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", orderID).Error; err != nil {
			return err
		}
		hctx, err := quiet(ctx, tx, erasure.IsTombstoneID(row.CustomerID))
		if err != nil {
			return err
		}
		switch row.State {
		case domain.StateCompleted:
			result = domain.CompleteResultAlreadyCompleted
			return nil
		case domain.StateCancelled:
			result = domain.CompleteResultCancelled
			return nil
		case domain.StateRejected:
			result = domain.CompleteResultRejected
			return nil
		}
		if err := tx.Model(&OrderTable{}).Where("id = ?", orderID).
			Updates(map[string]any{"state": domain.StateCompleted, "updated_at": at.UTC()}).Error; err != nil {
			return err
		}
		row.State = domain.StateCompleted
		evt := completed(toDomain(row))
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(hctx),
		}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("db complete order failed: %w", err)
	}
	return result, nil
}

func (r *postgresRepo) ReviewOrder(ctx context.Context, orderID, decision string, at time.Time, answer func(domain.ProductOrder, string) domain.OutboxEvent) error {
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// The row lock serialises concurrent decisions on one order, so exactly one of them sees it
		// held and moves it; the others read the new state and answer already_applied or conflict.
		var row OrderTable
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", orderID).Error; err != nil {
			return err
		}
		hctx, err := quiet(ctx, tx, erasure.IsTombstoneID(row.CustomerID))
		if err != nil {
			return err
		}
		state, result := domain.Review(row.State, decision)
		if result == domain.ReviewResultApplied {
			if err := tx.Model(&OrderTable{}).Where("id = ?", orderID).
				Updates(map[string]any{"state": state, "updated_at": at.UTC()}).Error; err != nil {
				return err
			}
			row.State = state
		}
		evt := answer(toDomain(row), result)
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(hctx),
		}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("db review order failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) RecordFulfilment(ctx context.Context, cmd domain.FulfilmentCommand, at time.Time, changed func(domain.ProductOrder, string) domain.OutboxEvent) (string, error) {
	var result string
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// The row lock serialises concurrent events of one order, so each sees the state the
		// previous one recorded and the ordering rule cannot be raced.
		var row OrderTable
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", cmd.OrderID).Error; err != nil {
			return err
		}
		hctx, err := quiet(ctx, tx, erasure.IsTombstoneID(row.CustomerID))
		if err != nil {
			return err
		}
		order := toDomain(row)
		// The service order's failure reason is free text: an order that was anonymised does not get
		// one back from an event that arrives after the erase.
		if erasure.IsTombstoneID(row.CustomerID) {
			cmd.Reason = ""
		}
		result = domain.ApplyFulfilment(order.Fulfilment, cmd)
		if result != domain.FulfilmentApplied {
			return nil
		}
		previous := ""
		if order.Fulfilment != nil {
			previous = order.Fulfilment.State
		}
		if err := tx.Model(&OrderTable{}).Where("id = ?", cmd.OrderID).Updates(map[string]any{
			"fulfilment_service_order_id": cmd.ServiceOrderID, "fulfilment_state": cmd.State,
			"fulfilment_reason": cmd.Reason, "fulfilment_at": cmd.At.UTC(), "fulfilment_nothing_to_fulfil": cmd.NothingToFulfil, "updated_at": at.UTC(),
		}).Error; err != nil {
			return err
		}
		order.Fulfilment = &domain.Fulfilment{ServiceOrderID: cmd.ServiceOrderID, State: cmd.State, Reason: cmd.Reason, At: cmd.At.UTC(), NothingToFulfil: cmd.NothingToFulfil}
		evt := changed(order, previous)
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(hctx),
		}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("db record fulfilment failed: %w", err)
	}
	return result, nil
}

func (r *postgresRepo) RecordInstallation(ctx context.Context, cmd domain.InstallationCommand, at time.Time, installed func(domain.ProductOrder) domain.OutboxEvent) (string, string, error) {
	var result, state string
	err := r.withUser(ctx, func(tx *gorm.DB) error {
		// The row lock serialises concurrent events of one order, so the first visit is the one
		// that stands whatever the interleaving.
		var row OrderTable
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", cmd.OrderID).Error; err != nil {
			return err
		}
		hctx, err := quiet(ctx, tx, erasure.IsTombstoneID(row.CustomerID))
		if err != nil {
			return err
		}
		order := toDomain(row)
		state = order.State
		result = domain.ApplyInstallation(order.Installation, cmd)
		if result != domain.InstallationApplied {
			return nil
		}
		completed := cmd.CompletedAt.UTC()
		if err := tx.Model(&OrderTable{}).Where("id = ?", cmd.OrderID).Updates(map[string]any{
			"installation_work_order_id": cmd.WorkOrderID, "installation_completed_at": completed, "updated_at": at.UTC(),
		}).Error; err != nil {
			return err
		}
		order.Installation = &domain.Installation{WorkOrderID: cmd.WorkOrderID, CompletedAt: completed}
		evt := installed(order)
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(hctx),
		}).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", domain.ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("db record installation failed: %w", err)
	}
	return result, state, nil
}

func (r *postgresRepo) GetOrder(ctx context.Context, id string) (domain.ProductOrder, error) {
	var row OrderTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.ProductOrder{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.ProductOrder{}, fmt.Errorf("db get order failed: %w", err)
	}
	return toDomain(row), nil
}

func (r *postgresRepo) ListOrders(ctx context.Context, filter domain.OrderFilter, offset, limit int) ([]domain.ProductOrder, error) {
	var rows []OrderTable
	q := r.db.WithContext(ctx)
	if filter.Kind != "" {
		q = q.Where("kind = ?", filter.Kind)
	}
	switch filter.Fulfilment {
	case "":
	case domain.FulfilmentOpen:
		q = q.Where("(fulfilment_state IS NULL OR fulfilment_state IN ?)", []string{domain.FulfilmentAcknowledged, domain.FulfilmentInProgress})
	default:
		q = q.Where("fulfilment_state = ?", filter.Fulfilment)
	}
	if !filter.Before.IsZero() {
		q = q.Where("created_at < ?", filter.Before.UTC())
	}
	if err := q.Order("created_at DESC, id").Offset(offset).Limit(limit).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list orders failed: %w", err)
	}
	orders := make([]domain.ProductOrder, len(rows))
	for i, row := range rows {
		orders[i] = toDomain(row)
	}
	return orders, nil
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

func (r *postgresRepo) PruneOutbox(ctx context.Context, before time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Where("status = ? AND created_at < ?", domain.OutboxStatusPublished, before).Delete(&OutboxTable{})
	if res.Error != nil {
		return 0, fmt.Errorf("db prune outbox failed: %w", res.Error)
	}
	return res.RowsAffected, nil
}
