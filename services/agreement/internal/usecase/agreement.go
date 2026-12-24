// Package usecase implements the Agreement use cases.
package usecase

import (
	"context"
	"time"

	"github.com/google/uuid"

	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

type agreementUseCase struct {
	repo ports.Repository
	now  func() time.Time
	// validity is how long a new agreement can be signed or declined.
	validity time.Duration
}

// NewAgreementUseCase returns the agreement use case over its repository. A new agreement is
// valid for validity.
func NewAgreementUseCase(repo ports.Repository, validity time.Duration) ports.AgreementUseCase {
	return &agreementUseCase{repo: repo, now: time.Now, validity: validity}
}

// OrderCompleted creates the agreement of the completed order (idempotent per order: the
// repository keeps the first one).
func (u *agreementUseCase) OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	agreement, err := domain.AgreementOf(evt, u.now(), u.validity)
	if err != nil {
		return err
	}
	return u.repo.CreateAgreement(ctx, agreement)
}

func (u *agreementUseCase) GetAgreement(ctx context.Context, id string) (domain.Agreement, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Agreement{}, domain.ErrNotFound
	}
	return u.repo.GetAgreement(ctx, id)
}

func (u *agreementUseCase) ListAgreements(ctx context.Context, f ports.Filter, offset, limit int) ([]domain.Agreement, error) {
	return u.repo.ListAgreements(ctx, f, offset, limit)
}

func (u *agreementUseCase) SignAgreement(ctx context.Context, id, state, representation string) (domain.Agreement, error) {
	a, err := u.GetAgreement(ctx, id)
	if err != nil {
		return domain.Agreement{}, err
	}
	signed, changed, err := a.Sign(state, representation, u.now())
	if err != nil || !changed {
		return signed, err
	}
	if err := u.repo.SaveSignature(ctx, signed, a.SignatureState); err != nil {
		return domain.Agreement{}, err
	}
	return signed, nil
}
