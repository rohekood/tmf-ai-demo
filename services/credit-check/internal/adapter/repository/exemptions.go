package repository

import (
	"context"
	"errors"
	"regexp"
	"time"

	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

type exemptionRepo struct {
	db   *gorm.DB
	keys *erasure.Keys
}

// NewExemptionStore returns the PostgreSQL store of the credit exemptions. Every write runs in a
// transaction that first sets app.current_user to the acting operator, so the audit trigger
// attributes it (docs/architecture/POSTGRES_STANDARDS.md s.5); a write cannot reach the table
// without one. A grant to a customer in the tombstone ledger is refused (domain.ErrCustomerErased):
// the erase must not be undone through the admin API (PERSONAL_DATA.md 4.5); keys derive the ledger ref.
func NewExemptionStore(db *gorm.DB, keys *erasure.Keys) ports.ExemptionStore {
	return &exemptionRepo{db: db, keys: keys}
}

// uuidPattern is the text form of an exemption id; anything else is no exemption, so a malformed id
// in a URL is a not-found rather than a database error.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ActiveFor implements ports.ExemptionStore.
func (r *exemptionRepo) ActiveFor(ctx context.Context, customerID string) ([]domain.Exemption, error) {
	var rows []CreditExemptionTable
	if err := r.db.WithContext(ctx).Where("customer_id = ? AND revoked_at IS NULL", domain.CanonicalCustomerID(customerID)).Find(&rows).Error; err != nil {
		return nil, err
	}
	return toExemptions(rows), nil
}

// List implements ports.ExemptionStore. The status filter is the SQL form of
// domain.Exemption.StatusAt, so the page and the status shown agree. The total counts through the
// same filtered query as the page (exemptionFilter), so the two cannot drift apart.
func (r *exemptionRepo) List(ctx context.Context, q ports.ExemptionQuery) ([]domain.Exemption, int, error) {
	var total int64
	var rows []CreditExemptionTable
	err := exemptionFilter(r.db.WithContext(ctx).Model(&CreditExemptionTable{}), q).Count(&total).Error
	if err == nil {
		err = exemptionFilter(r.db.WithContext(ctx), q).Order("created_at DESC, id").Limit(q.Limit).Offset(q.Offset).Find(&rows).Error
	}
	if err != nil {
		return nil, 0, err
	}
	return toExemptions(rows), int(total), nil
}

// exemptionFilter adds q's customer and status predicates (never its paging) to tx.
func exemptionFilter(tx *gorm.DB, q ports.ExemptionQuery) *gorm.DB {
	if customerID := domain.CanonicalCustomerID(q.CustomerID); customerID != "" {
		tx = tx.Where("customer_id = ?", customerID)
	}
	switch q.Status {
	case domain.ExemptionRevoked:
		tx = tx.Where("revoked_at IS NOT NULL")
	case domain.ExemptionScheduled:
		tx = tx.Where("revoked_at IS NULL AND valid_from > ?", q.Now)
	case domain.ExemptionExpired:
		tx = tx.Where("revoked_at IS NULL AND valid_from <= ? AND valid_until IS NOT NULL AND valid_until <= ?", q.Now, q.Now)
	case domain.ExemptionActive:
		tx = tx.Where("revoked_at IS NULL AND valid_from <= ? AND (valid_until IS NULL OR valid_until > ?)", q.Now, q.Now)
	}
	return tx
}

// Create implements ports.ExemptionStore.
func (r *exemptionRepo) Create(ctx context.Context, actor string, e domain.Exemption) (domain.Exemption, error) {
	e.CustomerID = domain.CanonicalCustomerID(e.CustomerID)
	row := CreditExemptionTable{
		CustomerID: e.CustomerID, Currency: e.Currency, Reason: e.Reason, GrantedBy: e.GrantedBy,
		ValidFrom: e.ValidFrom, ValidUntil: e.ValidUntil,
	}
	ref := r.keys.CustomerRef(e.CustomerID)
	err := r.inTx(ctx, actor, func(tx *gorm.DB) error {
		if err := lockCustomer(tx, ref); err != nil {
			return err
		}
		erased, err := customerErased(tx, ref)
		if err != nil {
			return err
		}
		if erased {
			return domain.ErrCustomerErased
		}
		// The id comes from the column default; RETURNING hands it and the timestamps back.
		return tx.Raw(`INSERT INTO credit_exemptions (customer_id, currency, reason, granted_by, valid_from, valid_until)
			VALUES (?, ?, ?, ?, ?, ?) RETURNING *`,
			row.CustomerID, row.Currency, row.Reason, row.GrantedBy, row.ValidFrom, row.ValidUntil).Scan(&row).Error
	})
	if err != nil {
		return domain.Exemption{}, err
	}
	return toExemption(row), nil
}

// Revoke implements ports.ExemptionStore: the update touches only a row not yet revoked, so the
// first revocation (who and when) is the one kept.
func (r *exemptionRepo) Revoke(ctx context.Context, actor, id string, at time.Time) (domain.Exemption, error) {
	if !uuidPattern.MatchString(id) {
		return domain.Exemption{}, domain.ErrExemptionNotFound
	}
	var row CreditExemptionTable
	err := r.inTx(ctx, actor, func(tx *gorm.DB) error {
		if err := tx.Raw(`UPDATE credit_exemptions SET revoked_at = ?, revoked_by = ?, updated_at = CURRENT_TIMESTAMP
			WHERE id = ? AND revoked_at IS NULL RETURNING *`, at, actor, id).Scan(&row).Error; err != nil {
			return err
		}
		if row.ID != "" {
			return nil
		}
		// Not updated: already revoked (return it as it is) or unknown.
		var existing []CreditExemptionTable
		if err := tx.Limit(1).Find(&existing, "id = ?", id).Error; err != nil {
			return err
		}
		if len(existing) == 0 {
			return domain.ErrExemptionNotFound
		}
		row = existing[0]
		return nil
	})
	if err != nil {
		return domain.Exemption{}, err
	}
	return toExemption(row), nil
}

// inTx runs fn in a transaction whose first statement names the audit user.
func (r *exemptionRepo) inTx(ctx context.Context, actor string, fn func(tx *gorm.DB) error) error {
	if actor == "" {
		return errors.New("an acting user is required to write a credit exemption")
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", actor).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

func toExemptions(rows []CreditExemptionTable) []domain.Exemption {
	out := make([]domain.Exemption, 0, len(rows))
	for _, row := range rows {
		out = append(out, toExemption(row))
	}
	return out
}

func toExemption(row CreditExemptionTable) domain.Exemption {
	e := domain.Exemption{
		ID: row.ID, CustomerID: row.CustomerID, Currency: row.Currency, Reason: row.Reason, GrantedBy: row.GrantedBy,
		ValidFrom: row.ValidFrom, ValidUntil: row.ValidUntil, RevokedAt: row.RevokedAt, CreatedAt: row.CreatedAt,
	}
	if row.RevokedBy != nil {
		e.RevokedBy = *row.RevokedBy
	}
	return e
}
