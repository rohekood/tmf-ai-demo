// Package repository is the PostgreSQL adapter of ports.Repository.
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that carries no user.
var systemUser = audituser.SystemUser("agreement")

type postgresRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// NewRepository returns the PostgreSQL repository. keys turn a customer id into the customer_ref of
// the tombstone ledger, which every write that could recreate an erased customer's data checks
// (PERSONAL_DATA.md 4.5).
func NewRepository(db *gorm.DB, keys *erasure.Keys) ports.Repository {
	return &postgresRepo{db: db, keys: keys}
}

func toRow(a domain.Agreement) AgreementTable {
	// Marshalling slices of plain string structs cannot fail.
	items, _ := json.Marshal(a.Items)
	terms, _ := json.Marshal(a.Terms)
	return AgreementTable{
		ID: a.ID, OrderID: a.OrderID, SagaID: a.SagaID, CustomerID: a.CustomerID, Name: a.Name,
		AgreementType: a.Type, Version: a.Version, Items: string(items), Terms: string(terms),
		ValidFrom: a.ValidFrom, ValidUntil: a.ValidUntil, SignatureState: a.SignatureState,
		SignatureRepresentation: a.SignatureRepresentation, SignedAt: a.SignedAt,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

func toDomain(row AgreementTable) (domain.Agreement, error) {
	a := domain.Agreement{
		ID: row.ID, OrderID: row.OrderID, SagaID: row.SagaID, CustomerID: row.CustomerID, Name: row.Name,
		Type: row.AgreementType, Version: row.Version, ValidFrom: row.ValidFrom.UTC(), ValidUntil: row.ValidUntil.UTC(),
		SignatureState: row.SignatureState, SignatureRepresentation: row.SignatureRepresentation,
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
	}
	if row.SignedAt != nil {
		signed := row.SignedAt.UTC()
		a.SignedAt = &signed
	}
	if err := json.Unmarshal([]byte(row.Items), &a.Items); err != nil {
		return domain.Agreement{}, fmt.Errorf("decode items of agreement %s: %w", row.ID, err)
	}
	if err := json.Unmarshal([]byte(row.Terms), &a.Terms); err != nil {
		return domain.Agreement{}, fmt.Errorf("decode terms of agreement %s: %w", row.ID, err)
	}
	return a, nil
}

// withAuditUser runs fn in a transaction whose first statements make the audit trigger attribute
// the writes (docs/architecture/POSTGRES_STANDARDS.md s.5) and guard against a late write of an
// erased customer (PERSONAL_DATA.md 4.5). The actor is the user of the message or request, which
// is a customer's own id for a self-service signature; the transaction takes an advisory lock on the
// customer_ref of every id it writes (the actor's and, for a new agreement, the customer's: in
// sorted order, so two transactions never wait for each other), the same lock the erase takes before
// it writes the ledger. So a write either commits first (and the erase redacts its audit row) or
// sees the ledger and writes the system user as the actor instead of the erased customer's id.
// fn gets the ids that turned out to be erased.
func (r *postgresRepo) withAuditUser(ctx context.Context, customerID string, fn func(tx *gorm.DB, customerErased bool) error) error {
	user := audituser.FromContext(ctx, systemUser)
	customerID = domain.CanonicalCustomerID(customerID)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		refs := map[string]string{} // id -> customer_ref, for the ids the ledger can hold
		if user != systemUser {
			refs[user] = r.keys.CustomerRef(user)
		}
		if customerID != "" {
			refs[customerID] = r.keys.CustomerRef(customerID)
		}
		erased := map[string]bool{}
		for _, ref := range sortedRefs(refs) {
			if err := lockCustomer(tx, ref); err != nil {
				return err
			}
		}
		for id, ref := range refs {
			var e bool
			if err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&e).Error; err != nil {
				return err
			}
			erased[id] = e
		}
		if erased[user] {
			// An erased customer's id never enters the audit trail again.
			user = systemUser
		}
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}
		return fn(tx, customerID != "" && erased[customerID])
	})
}

// sortedRefs returns the distinct refs in ascending order: the order every transaction locks them.
func sortedRefs(refs map[string]string) []string {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		out = append(out, ref)
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// CreateAgreement inserts the agreement. The unique order_id makes a redelivery a no-op. An
// agreement of a customer the ledger holds is stored anonymised, under a tombstone id of its own: it
// is a legal record (D3, PERSONAL_DATA.md 4.5) and must not carry the erased id.
func (r *postgresRepo) CreateAgreement(ctx context.Context, a domain.Agreement) error {
	a.CustomerID = domain.CanonicalCustomerID(a.CustomerID)
	err := r.withAuditUser(ctx, a.CustomerID, func(tx *gorm.DB, customerErased bool) error {
		if customerErased {
			a = a.Anonymised(erasure.NewTombstoneID())
		}
		row := toRow(a)
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "order_id"}}, DoNothing: true}).Create(&row).Error
	})
	if err != nil {
		return fmt.Errorf("db create agreement failed: %w", err)
	}
	return nil
}

func (r *postgresRepo) GetAgreement(ctx context.Context, id string) (domain.Agreement, error) {
	var row AgreementTable
	err := r.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Agreement{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Agreement{}, fmt.Errorf("db get agreement failed: %w", err)
	}
	return toDomain(row)
}

func (r *postgresRepo) ListAgreements(ctx context.Context, f ports.Filter, offset, limit int) ([]domain.Agreement, error) {
	q := r.db.WithContext(ctx).Order("created_at DESC, id").Offset(offset).Limit(limit)
	if f.CustomerID != "" {
		q = q.Where("customer_id = ?", domain.CanonicalCustomerID(f.CustomerID))
	}
	if f.OrderID != "" {
		q = q.Where("order_id = ?", f.OrderID)
	}
	var rows []AgreementTable
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("db list agreements failed: %w", err)
	}
	out := make([]domain.Agreement, len(rows))
	for i, row := range rows {
		a, err := toDomain(row)
		if err != nil {
			return nil, err
		}
		out[i] = a
	}
	return out, nil
}

// SaveSignature updates the signature fields only while the stored state is still from, so two
// concurrent answers cannot both win, and never on an anonymised row: an erase that commits between
// the caller's read and this write leaves a tombstone customer id, and the answer then fails with
// domain.ErrCustomerErased (the same 409 as an answer read after the erase).
func (r *postgresRepo) SaveSignature(ctx context.Context, a domain.Agreement, from string) error {
	var affected int64
	err := r.withAuditUser(ctx, "", func(tx *gorm.DB, _ bool) error {
		res := tx.Model(&AgreementTable{}).Where("id = ? AND signature_state = ? AND customer_id NOT LIKE ?", a.ID, from, tombstoneLike).Updates(map[string]any{
			"signature_state": a.SignatureState, "signature_representation": a.SignatureRepresentation,
			"signed_at": a.SignedAt, "updated_at": a.UpdatedAt,
		})
		affected = res.RowsAffected
		return res.Error
	})
	if err != nil {
		return fmt.Errorf("db save signature failed: %w", err)
	}
	if affected == 0 {
		var erased int64
		if err := r.db.WithContext(ctx).Model(&AgreementTable{}).Where("id = ? AND customer_id LIKE ?", a.ID, tombstoneLike).Count(&erased).Error; err != nil {
			return fmt.Errorf("db save signature failed: %w", err)
		}
		if erased > 0 {
			return domain.ErrCustomerErased
		}
		return domain.ErrInvalidTransition
	}
	return nil
}

// tombstoneLike matches the customer id of an anonymised row (domain.IsTombstone in SQL).
const tombstoneLike = "erased-%"
