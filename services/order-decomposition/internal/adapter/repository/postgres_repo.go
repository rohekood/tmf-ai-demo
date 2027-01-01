// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("order-decomposition")

type postgresRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// NewRepository returns the PostgreSQL repository. WithErasureKeys turns on the tombstone ledger
// checks of the writes.
func NewRepository(db *gorm.DB, opts ...Option) ports.Repository {
	return &postgresRepo{db: db, keys: apply(opts).keys}
}

// withUser runs fn in a transaction whose first statement sets app.current_user, so the audit
// trigger attributes the writes (docs/architecture/POSTGRES_STANDARDS.md s.5).
func (r *postgresRepo) withUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	user := audituser.FromContext(ctx, systemUser)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// withCustomerActor is withUser for a write made on behalf of a customer. A write made by an erased
// customer as the acting user (a late event of theirs) is audited as the system, and fn is told so
// (actorErased): the customer's id must not come back where no later erase would redact it. The
// ledger check holds the customer's lock until the commit.
func (r *postgresRepo) withCustomerActor(ctx context.Context, fn func(tx *gorm.DB, actorErased bool) error) error {
	actor := audituser.FromContext(ctx, systemUser)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		user, actorErased := actor, false
		if actor != systemUser {
			gone, err := erased(ctx, r.keys, tx.Statement.ConnPool, actor)
			if err != nil {
				return err
			}
			if gone {
				user, actorErased = systemUser, true
			}
		}
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx, actorErased)
	})
}

func toRow(d domain.Decomposition) DecompositionTable {
	// Marshalling plain structs and slices of strings cannot fail.
	so, _ := json.Marshal(d.ServiceOrder)
	unmapped, _ := json.Marshal(d.UnmappedItems)
	return DecompositionTable{
		ID: d.ID, OrderID: d.OrderID, SagaID: d.SagaID, CustomerID: d.CustomerID,
		ServiceOrder: string(so), UnmappedItems: string(unmapped), CreatedAt: d.CreatedAt, UpdatedAt: d.CreatedAt,
	}
}

// SaveDecomposition inserts the decomposition; the unique order_id makes a redelivery a no-op, and
// the outbox row is written only when the insert took place, in the same transaction. For an erased
// customer (the tombstone ledger, PERSONAL_DATA.md s.4.5) the decomposition is a legal record (D3)
// and is kept, but anonymised under a tombstone id of its own, with no place id, and its outbox row
// carries no user.
func (r *postgresRepo) SaveDecomposition(ctx context.Context, d domain.Decomposition, build func(domain.Decomposition) *domain.OutboxEvent) (bool, error) {
	stored := false
	err := r.withCustomerActor(ctx, func(tx *gorm.DB, actorErased bool) error {
		gone, err := erased(ctx, r.keys, tx.Statement.ConnPool, d.CustomerID)
		if err != nil {
			return err
		}
		if gone {
			d = d.Anonymised(erasure.NewTombstoneID())
		}
		row := toRow(d)
		res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "order_id"}}, DoNothing: true}).Create(&row)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		stored = true
		evt := build(d)
		if evt == nil {
			return nil
		}
		return tx.Create(&OutboxTable{
			ID: evt.ID, Topic: evt.Topic, Payload: evt.Payload, Status: evt.Status, CreatedAt: evt.CreatedAt,
			Headers: outboxHeaders(ctx, actorErased || gone),
		}).Error
	})
	if err != nil {
		return false, fmt.Errorf("db save decomposition failed: %w", err)
	}
	return stored, nil
}

// outboxHeaders returns the headers stored on the outbox row, per the GAP-012 contract
// (docs/design/01_architecture_eda.md s.4.2): a JSON object with the keys user, X-User-ID (the
// acting user) and X-Correlation-ID (of the message being handled). The Authorization bearer token
// is never stored, because the row sits at rest in the database; the relay re-attaches only these
// keys. nil when ctx holds none. noUser leaves the user keys out (the row is written on behalf of
// an erased customer).
func outboxHeaders(ctx context.Context, noUser bool) []byte {
	headers := map[string]string{}
	user, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
	if user == "" {
		user, _ = ctx.Value(rabbitmq.ContextKeyUser).(string)
	}
	if user != "" && !noUser {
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
