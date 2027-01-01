package usecase

import (
	"context"
	"errors"

	"tmf/services/account-payment/internal/core/domain"
)

// CollectBill charges the bill to the customer's account with the method on file. Everything runs
// under the payment lock of (account, bill key), the lock a repeated capture of that key takes
// too, so two replicas collecting one bill are serialised: the second finds the first's payment.
// The stored payment is looked up first and answered as it is, so a collection never depends on
// the method on file being the same as the first time (a replay is not a new charge) and a retry
// never reaches the gateway. Only a bill that was never charged resolves the method and asks the
// gateway, with the bill's key, which the gateway honours too (a crash between its answer and our
// row asks again with the same key). It charges only under the customer's consent to recurring
// charges with that method, given at least ConsentClockSkew before the bill was issued and not withdrawn (section 3c of
// the ARCHITECTURE.md); a replay of a stored payment needs none, it is not a new charge.
func (u *useCase) CollectBill(ctx context.Context, req domain.CollectRequest) (domain.Payment, bool, error) {
	if err := req.Validate(); err != nil {
		return domain.Payment{}, false, err
	}
	account, found, err := u.accountOf(ctx, req.CustomerID)
	if err != nil {
		return domain.Payment{}, false, err
	}
	if !found {
		return domain.Payment{}, false, domain.ErrUnknownAccount
	}
	var (
		p        domain.Payment
		replayed bool
	)
	err = u.repo.WithPaymentLock(ctx, account.ID, domain.BillKeyFor(req.BillID), func(ctx context.Context) error {
		var err error
		p, replayed, err = u.collectUnderLock(ctx, account.ID, req)
		return err
	})
	if err != nil {
		return domain.Payment{}, false, err
	}
	return p, replayed, nil
}

func (u *useCase) collectUnderLock(ctx context.Context, accountID string, req domain.CollectRequest) (domain.Payment, bool, error) {
	existing, err := u.repo.GetPaymentByKey(ctx, accountID, domain.BillKeyFor(req.BillID))
	if err == nil {
		if existing.Currency != req.Currency || existing.AmountMinor != req.AmountMinor || existing.BillID != req.BillID {
			return domain.Payment{}, false, domain.ErrKeyReused
		}
		return existing, true, nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return domain.Payment{}, false, err
	}
	method, err := u.repo.PaymentMethodOnFile(ctx, accountID)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Payment{}, false, domain.ErrNoPaymentMethod
	}
	if err != nil {
		return domain.Payment{}, false, err
	}
	// No charge without the customer's agreement to be charged with this method, given before the bill
	// was issued and not withdrawn. Read under the lock: a withdrawal waits for this charge or is seen by it.
	if err := u.requireConsent(ctx, accountID, method, req); err != nil {
		return domain.Payment{}, false, err
	}
	capture := req.CaptureRequestFor(accountID, method)
	if err := capture.Validate(); err != nil {
		return domain.Payment{}, false, err
	}
	return u.capture(ctx, capture)
}
