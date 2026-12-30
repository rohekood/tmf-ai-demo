package postgres

import (
	"context"
	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"

	"gorm.io/gorm"
)

// SystemUser is the audit identity of a transaction that carries no user.
var SystemUser = audituser.SystemUser("customer-management")

type TransactionManager struct {
	db *gorm.DB
}

func NewTransactionManager(db *gorm.DB) *TransactionManager {
	return &TransactionManager{db: db}
}

// RunInTransaction executes fn in one transaction and hands it a context carrying it; fn's
// error rolls everything back, otherwise it commits. When ctx already carries a transaction fn
// joins it (no second transaction on another connection, no savepoint, no second audit
// setting), so a failing fn aborts the whole unit of work.
func (tm *TransactionManager) RunInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	if tx, ok := ctx.Value(txKey{}).(*gorm.DB); ok && tx != nil {
		return fn(ctx)
	}
	return tm.db.Transaction(func(tx *gorm.DB) error {
		// The audit trigger attributes every row change to the acting user, or to the service's
		// system user for a message that carries none.
		user := SystemUser
		if userID, ok := ctx.Value(domain.UserContextKey).(string); ok && userID != "" {
			user = erasure.CanonicalCustomerID(userID)
		}
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error; err != nil {
			return err
		}

		// Inject tx into context
		txCtx := context.WithValue(ctx, txKey{}, tx)
		return fn(txCtx)
	})
}
