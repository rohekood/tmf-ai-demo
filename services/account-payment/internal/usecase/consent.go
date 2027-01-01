package usecase

import (
	"context"

	"github.com/google/uuid"

	"tmf/services/account-payment/internal/core/domain"
)

// RecordConsent stores the agreement on the customer's billing account, for a payment method the
// account paid with (another customer's token is refused: domain.ErrUnknownPaymentMethod). The time is this service's
// clock, never the caller's, so a consent cannot be backdated to cover bills issued before it.
func (u *useCase) RecordConsent(ctx context.Context, req domain.ConsentRequest) (domain.Consent, bool, error) {
	if err := req.Validate(); err != nil {
		return domain.Consent{}, false, err
	}
	account, found, err := u.accountOf(ctx, req.CustomerID)
	if err != nil {
		return domain.Consent{}, false, err
	}
	if !found {
		return domain.Consent{}, false, domain.ErrUnknownAccount
	}
	owned, err := u.repo.HasPaymentMethod(ctx, account.ID, req.PaymentMethodRef)
	if err != nil {
		return domain.Consent{}, false, err
	}
	if !owned {
		return domain.Consent{}, false, domain.ErrUnknownPaymentMethod
	}
	c, created, err := u.repo.SaveConsent(ctx, domain.NewConsent(uuid.NewString(), account.ID, req, u.now()))
	if err != nil {
		return domain.Consent{}, false, err
	}
	c.CustomerID = account.CustomerID
	return c, created, nil
}

// WithdrawConsent withdraws the consent; the row stays as the proof of what was agreed and until when.
func (u *useCase) WithdrawConsent(ctx context.Context, id string) (domain.Consent, bool, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Consent{}, false, domain.ErrNotFound
	}
	changed, err := u.repo.WithdrawConsent(ctx, id, u.now())
	if err != nil {
		return domain.Consent{}, false, err
	}
	c, err := u.GetConsent(ctx, id)
	return c, changed, err
}

func (u *useCase) GetConsent(ctx context.Context, id string) (domain.Consent, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Consent{}, domain.ErrNotFound
	}
	c, err := u.repo.GetConsent(ctx, id)
	if err != nil {
		return domain.Consent{}, err
	}
	return u.withCustomer(ctx, c)
}

func (u *useCase) ListConsents(ctx context.Context, customerID string, offset, limit int) ([]domain.Consent, error) {
	accountID := ""
	if customerID != "" {
		account, found, err := u.accountOf(ctx, customerID)
		if err != nil || !found {
			return nil, err
		}
		accountID = account.ID
	}
	list, err := u.repo.ListConsents(ctx, accountID, offset, limit)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i], err = u.withCustomer(ctx, list[i]); err != nil {
			return nil, err
		}
	}
	return list, nil
}

func (u *useCase) withCustomer(ctx context.Context, c domain.Consent) (domain.Consent, error) {
	a, err := u.repo.GetAccount(ctx, c.AccountID)
	if err != nil {
		return domain.Consent{}, err
	}
	c.CustomerID = a.CustomerID
	return c, nil
}

// requireConsent is the check of an off-session charge, made under the payment lock with the method
// that is about to be charged: the customer must have agreed to recurring charges with it.
func (u *useCase) requireConsent(ctx context.Context, accountID, method string, req domain.CollectRequest) error {
	consents, err := u.repo.ConsentsFor(ctx, accountID, method)
	if err != nil {
		return err
	}
	return domain.ConsentFor(consents, req.BillIssuedAt)
}
