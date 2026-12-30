package usecase

import (
	"context"

	"tmf/services/account-payment/internal/core/domain"
)

// RefundBillPayment gives a bill payment back, under the lock of its capture (account and
// idempotency key), the one a repeated capture takes too. The payment is read again under the lock:
// two operators refunding one payment are serialised and the second finds it refunded, so the
// gateway is asked once (and its own refund key would answer the same anyway).
func (u *useCase) RefundBillPayment(ctx context.Context, paymentID string) (domain.BillRefundResult, error) {
	p, err := u.GetPayment(ctx, paymentID)
	if err != nil {
		return domain.BillRefundResult{}, err
	}
	if p.BillID == "" {
		return domain.BillRefundResult{}, domain.ErrNotBillPayment
	}
	var res domain.BillRefundResult
	err = u.repo.WithPaymentLock(ctx, p.AccountID, p.IdempotencyKey, func(ctx context.Context) error {
		var err error
		res, err = u.refundBillUnderLock(ctx, p.ID)
		return err
	})
	if err != nil {
		return domain.BillRefundResult{}, err
	}
	return res, nil
}

func (u *useCase) refundBillUnderLock(ctx context.Context, paymentID string) (domain.BillRefundResult, error) {
	p, err := u.repo.GetPayment(ctx, paymentID)
	if err != nil {
		return domain.BillRefundResult{}, err
	}
	acc, err := u.repo.GetAccount(ctx, p.AccountID)
	if err != nil {
		return domain.BillRefundResult{}, err
	}
	switch p.Status {
	case domain.PaymentRefunded:
		return domain.BillRefundResult{Outcome: domain.BillAlreadyRefunded, Payment: p, CustomerID: acc.CustomerID}, nil
	case domain.PaymentDone:
		refunded, err := u.refund(ctx, p, domain.RefundReasonOperator)
		if err != nil {
			return domain.BillRefundResult{}, err
		}
		return domain.BillRefundResult{Outcome: domain.BillRefunded, Payment: refunded, CustomerID: acc.CustomerID}, nil
	}
	return domain.BillRefundResult{}, domain.ErrNotRefundable
}
