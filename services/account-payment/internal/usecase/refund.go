package usecase

import (
	"context"

	"tmf/pkg/rabbitmq"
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
		return u.announceRefund(ctx, domain.BillRefundResult{Outcome: domain.BillAlreadyRefunded, Payment: p, CustomerID: acc.CustomerID})
	case domain.PaymentDone:
		refunded, err := u.refund(ctx, p, domain.RefundReasonOperator)
		if err != nil {
			return domain.BillRefundResult{}, err
		}
		return u.announceRefund(ctx, domain.BillRefundResult{Outcome: domain.BillRefunded, Payment: refunded, CustomerID: acc.CustomerID})
	}
	return domain.BillRefundResult{}, domain.ErrNotRefundable
}

// announceRefund stores evt.payment.refunded in the outbox, on the lock's transaction that also
// holds the refund: both commit together, so a stored refund always has its notice and the relay
// publishes it whenever the broker is reachable, with no operator retry. A repeat of an earlier
// refund stores the notice again (a refund whose notice was lost before the outbox existed is
// healed by repeating it); consumers tolerate the duplicate.
func (u *useCase) announceRefund(ctx context.Context, res domain.BillRefundResult) (domain.BillRefundResult, error) {
	body := domain.RefundedEventBody(res.Payment, res.Outcome, res.CustomerID)
	if err := u.repo.SaveOutboxEvent(ctx, rabbitmq.EvtPaymentRefunded, body); err != nil {
		return domain.BillRefundResult{}, err
	}
	return res, nil
}
