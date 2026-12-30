package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"tmf/services/account-payment/internal/core/domain"
)

// sagaLockAccount is the account part of the payment lock the saga operations take: the saga id
// alone names the lock, because a void does not know the customer's account. It is no account id
// (those are UUIDs), so it cannot collide with a capture's own (account, key) lock, which is taken
// inside it (lock order: the saga's, then the capture's, then the account row).
const sagaLockAccount = ""

// authorizeName is the name of the payment a saga's authorisation books.
const authorizeName = "Checkout"

// AuthorizeSagaPayment is the saga's PAYMENT step. Everything runs under the saga's lock, which
// VoidSagaPayment shares, so a void and an authorisation of one saga are serialised in whichever
// order they arrive: a void first leaves a record that makes the authorisation decline, an
// authorisation first is captured and the void then gives it back.
func (u *useCase) AuthorizeSagaPayment(ctx context.Context, p domain.SagaPayment) (domain.SagaPaymentResult, error) {
	sagaID, err := domain.CleanSagaID(p.SagaID)
	if err != nil {
		return domain.SagaPaymentResult{}, err
	}
	if p.AmountMinor == 0 {
		// A free cart (a free offering) has nothing to capture and no account to book it on.
		return domain.SagaPaymentResult{Authorized: true, TransactionID: domain.FreeTransactionPrefix + sagaID}, nil
	}

	var res domain.SagaPaymentResult
	err = u.repo.WithPaymentLock(ctx, sagaLockAccount, sagaID, func(ctx context.Context) error {
		var err error
		res, err = u.authorizeUnderLock(ctx, sagaID, p)
		return err
	})
	if err != nil {
		return domain.SagaPaymentResult{}, err
	}
	return res, nil
}

func declined(reason string) domain.SagaPaymentResult {
	return domain.SagaPaymentResult{Reason: reason}
}

func (u *useCase) authorizeUnderLock(ctx context.Context, sagaID string, p domain.SagaPayment) (domain.SagaPaymentResult, error) {
	voided, err := u.repo.IsVoided(ctx, sagaID)
	if err != nil {
		return domain.SagaPaymentResult{}, err
	}
	if voided {
		slog.WarnContext(ctx, "payment authorisation for a saga that was already voided; declined", "sagaId", sagaID)
		return declined(domain.DeclineSagaVoided), nil
	}

	account, found, err := u.accountOf(ctx, p.CustomerID)
	if err != nil {
		return domain.SagaPaymentResult{}, err
	}
	if !found {
		return declined(domain.DeclineNoBillingAccount), nil
	}

	pay, _, err := u.CapturePayment(ctx, domain.CaptureRequest{
		AccountID: account.ID, IdempotencyKey: sagaID, Name: authorizeName, Description: p.Description,
		PaymentMethodID: p.PaymentMethodID, Currency: p.Currency, AmountMinor: p.AmountMinor,
	})
	switch {
	case errors.Is(err, domain.ErrAccountNotActive):
		return declined(domain.DeclineAccountNotActive), nil
	case errors.Is(err, domain.ErrKeyReused):
		return declined(domain.DeclineKeyReused), nil
	case errors.Is(err, domain.ErrInvalid):
		return declined(domain.DeclineInvalidRequest), nil
	case err != nil:
		return domain.SagaPaymentResult{}, err
	}
	switch pay.Status {
	case domain.PaymentDone:
		return domain.SagaPaymentResult{Authorized: true, TransactionID: pay.GatewayReference}, nil
	case domain.PaymentVoided:
		// Only a void for this saga voids it, and that leaves the record checked above; a payment
		// voided some other way is not an authorisation anyone can use.
		return declined(domain.DeclineSagaVoided), nil
	}
	return declined(pay.DeclineReason), nil
}

// accountOf is the billing account of the customer, found false when the customer has none or is
// not a usable id (the command named no customer).
func (u *useCase) accountOf(ctx context.Context, customerID string) (domain.Account, bool, error) {
	customerID, err := domain.CleanCustomerID(customerID)
	if err != nil {
		return domain.Account{}, false, nil
	}
	accounts, err := u.repo.ListAccounts(ctx, customerID, 0, 1)
	if err != nil || len(accounts) == 0 {
		return domain.Account{}, false, err
	}
	return accounts[0], true, nil
}

// VoidSagaPayment records the saga as voided first, then gives back whatever it captured. Each
// step is idempotent, so a void that failed half way (the gateway answered, the row did not
// change) is simply repeated by the retry.
func (u *useCase) VoidSagaPayment(ctx context.Context, sagaID, reason string) (string, error) {
	sagaID, err := domain.CleanSagaID(sagaID)
	if err != nil {
		return "", err
	}
	var result string
	err = u.repo.WithPaymentLock(ctx, sagaLockAccount, sagaID, func(ctx context.Context) error {
		var err error
		result, err = u.voidUnderLock(ctx, sagaID, reason)
		return err
	})
	if err != nil {
		return "", err
	}
	return result, nil
}

func (u *useCase) voidUnderLock(ctx context.Context, sagaID, reason string) (string, error) {
	if err := u.repo.RecordVoid(ctx, sagaID, reason, u.now()); err != nil {
		return "", err
	}
	payments, err := u.repo.ListPaymentsByKey(ctx, sagaID)
	if err != nil {
		return "", err
	}
	result := domain.VoidResultNotAuthorized
	for _, p := range payments {
		switch p.Status {
		case domain.PaymentDone:
			if err := u.voidAtGateway(ctx, p.GatewayReference); err != nil {
				return "", err
			}
			if _, err := u.repo.VoidPayment(ctx, p.ID, u.now()); err != nil {
				return "", err
			}
			result = domain.VoidResultVoided
		case domain.PaymentVoided, domain.PaymentRefunded:
			// A payment the order's cancel already refunded is given back too: the compensation
			// does not ask the gateway again.
			if result != domain.VoidResultVoided {
				result = domain.VoidResultAlreadyVoided
			}
		}
	}
	return result, nil
}

func (u *useCase) voidAtGateway(ctx context.Context, reference string) error {
	gctx, cancel := u.gatewayCtx(ctx)
	defer cancel()
	if err := u.gateway.Void(gctx, reference); err != nil {
		return fmt.Errorf("payment gateway: %w", err)
	}
	return nil
}

// CancelSagaPayment gives the order's money back, under the same saga lock as the authorisation
// and the compensating void, so a cancel racing either is serialised with it in whichever order
// they arrive. Which operation gives the money back is decided by what the platform stored, never
// by the caller: a done payment was captured, so it is refunded (the order is completed and its
// capture may have settled); a payment already voided or refunded is left alone, so the saga's own
// compensation (cmd.payment.void) and this cancel never both give the money back; with nothing
// captured there is nothing to give back and the saga is remembered as voided instead, so a
// capture that is still on its way is declined.
func (u *useCase) CancelSagaPayment(ctx context.Context, sagaID, reason string) (domain.CancelPaymentResult, error) {
	sagaID, err := domain.CleanSagaID(sagaID)
	if err != nil {
		return domain.CancelPaymentResult{}, err
	}
	var res domain.CancelPaymentResult
	err = u.repo.WithPaymentLock(ctx, sagaLockAccount, sagaID, func(ctx context.Context) error {
		var err error
		res, err = u.cancelUnderLock(ctx, sagaID, reason)
		return err
	})
	if err != nil {
		return domain.CancelPaymentResult{}, err
	}
	return res, nil
}

func (u *useCase) cancelUnderLock(ctx context.Context, sagaID, reason string) (domain.CancelPaymentResult, error) {
	payments, err := u.repo.ListPaymentsByKey(ctx, sagaID)
	if err != nil {
		return domain.CancelPaymentResult{}, err
	}
	var res domain.CancelPaymentResult
	voidedBefore := false
	for _, p := range payments {
		switch p.Status {
		case domain.PaymentDone:
			refunded, err := u.refund(ctx, p, domain.RefundReasonOrderCancelled)
			if err != nil {
				return domain.CancelPaymentResult{}, err
			}
			res = domain.CancelPaymentResult{Outcome: domain.CancelRefunded, Payment: refunded}
		case domain.PaymentRefunded:
			if res.Outcome == "" {
				res = domain.CancelPaymentResult{Outcome: domain.CancelAlreadyRefunded, Payment: p}
			}
		case domain.PaymentVoided:
			voidedBefore = true
		}
	}
	switch {
	case res.Outcome != "":
		return res, nil
	case voidedBefore:
		return domain.CancelPaymentResult{Outcome: domain.VoidResultAlreadyVoided}, nil
	}
	if err := u.repo.RecordVoid(ctx, sagaID, reason, u.now()); err != nil {
		return domain.CancelPaymentResult{}, err
	}
	return domain.CancelPaymentResult{Outcome: domain.VoidResultNotAuthorized}, nil
}

// refund gives the whole of the done payment back and stores that it did. The gateway call comes
// first and carries the payment's own refund key: when storing fails after it, the retry finds the
// payment still done and asks again with the same key, so the provider refunds once.
func (u *useCase) refund(ctx context.Context, p domain.Payment, reason string) (domain.Payment, error) {
	req := domain.RefundRequest{
		AccountID: p.AccountID, IdempotencyKey: domain.RefundKeyFor(p.ID), PaymentReference: p.GatewayReference,
		Currency: p.Currency, AmountMinor: p.AmountMinor, Reason: reason,
	}
	gctx, cancel := u.gatewayCtx(ctx)
	defer cancel()
	res, err := u.gateway.Refund(gctx, req)
	if err != nil {
		return domain.Payment{}, fmt.Errorf("payment gateway: %w", err)
	}
	if !res.Refunded {
		return domain.Payment{}, fmt.Errorf("%w: %s", domain.ErrRefundDeclined, res.DeclineReason)
	}
	now := u.now()
	if _, err := u.repo.RefundPayment(ctx, p.ID, res.Reference, now); err != nil {
		return domain.Payment{}, err
	}
	p.Status, p.RefundedAt, p.RefundReference, p.UpdatedAt = domain.PaymentRefunded, now, res.Reference, now
	return p, nil
}
