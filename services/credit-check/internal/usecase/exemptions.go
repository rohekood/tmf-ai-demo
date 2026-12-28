package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// MaxExemptionList bounds one listing of exemptions.
const MaxExemptionList = 500

// ManageExemptions is the admin side of the credit exemptions: grant, revoke, list. The log line
// of each change is, with the audit trigger of the table, the trail of who exempted whom and why.
type ManageExemptions struct {
	store  ports.ExemptionStore
	logger *slog.Logger
	now    func() time.Time
}

// NewManageExemptions wires the use case over the store; now is its clock.
func NewManageExemptions(store ports.ExemptionStore, logger *slog.Logger, now func() time.Time) *ManageExemptions {
	return &ManageExemptions{store: store, logger: logger, now: now}
}

// Now implements ports.ExemptionAdminUseCase.
func (u *ManageExemptions) Now() time.Time { return u.now() }

// Grant implements ports.ExemptionAdminUseCase.
func (u *ManageExemptions) Grant(ctx context.Context, actor string, g ports.ExemptionGrant) (domain.Exemption, error) {
	e, err := domain.NewExemption(g.CustomerID, g.Currency, g.Reason, actor, g.ValidFrom, g.ValidUntil, u.now())
	if err != nil {
		return domain.Exemption{}, err
	}
	saved, err := u.store.Create(ctx, actor, e)
	if err != nil {
		return domain.Exemption{}, fmt.Errorf("store credit exemption: %w", err)
	}
	u.logger.InfoContext(ctx, "credit exemption granted", "exemptionId", saved.ID, "customerId", saved.CustomerID,
		"currency", saved.Currency, "grantedBy", actor, "validFrom", saved.ValidFrom, "validUntil", saved.ValidUntil)
	return saved, nil
}

// Revoke implements ports.ExemptionAdminUseCase.
func (u *ManageExemptions) Revoke(ctx context.Context, actor, id string) (domain.Exemption, error) {
	e, err := u.store.Revoke(ctx, actor, id, u.now())
	if err != nil {
		return domain.Exemption{}, err
	}
	u.logger.InfoContext(ctx, "credit exemption revoked", "exemptionId", e.ID, "customerId", e.CustomerID, "revokedBy", actor)
	return e, nil
}

// List implements ports.ExemptionAdminUseCase.
func (u *ManageExemptions) List(ctx context.Context, customerID string) ([]domain.Exemption, error) {
	return u.store.List(ctx, strings.TrimSpace(customerID), MaxExemptionList)
}
