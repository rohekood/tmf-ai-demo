package usecase

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
)

const billID = "b1b1b1b1-0000-4000-8000-000000000001"

// billPayment captures a payment that names a bill, on a fresh account.
func billPayment(t *testing.T) (*fakeRepo, *fakeGateway, *useCase, domain.Account, domain.Payment) {
	t.Helper()
	repo, gw, uc := setup()
	acc, err := uc.CreateAccount(context.Background(), "cust-1", "", "")
	require.NoError(t, err)
	req := request(acc.ID)
	req.BillID = billID
	p, _, err := uc.CapturePayment(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, domain.PaymentDone, p.Status)
	return repo, gw, uc, acc, p
}

func TestRefundBillPaymentGivesTheWholePaymentBack(t *testing.T) {
	repo, gw, uc, acc, p := billPayment(t)

	res, err := uc.RefundBillPayment(context.Background(), p.ID)
	require.NoError(t, err)

	assert.Equal(t, domain.BillRefunded, res.Outcome)
	assert.Equal(t, "cust-1", res.CustomerID, "the customer, the key Billing names the account by")
	assert.Equal(t, []domain.RefundRequest{{
		AccountID: acc.ID, IdempotencyKey: "refund-" + p.ID, PaymentReference: "ref-1",
		Currency: "EUR", AmountMinor: 1250, Reason: domain.RefundReasonOperator,
	}}, gw.refunds)
	stored, _ := repo.GetPayment(context.Background(), p.ID)
	assert.Equal(t, domain.PaymentRefunded, stored.Status)
	assert.Equal(t, "rf-1", stored.RefundReference)
	assert.Equal(t, stored, res.Payment)
	assert.Equal(t, []outboxRow{{"evt.payment.refunded", domain.RefundedEventBody(stored, domain.BillRefunded, "cust-1")}}, repo.outbox,
		"the notice is stored with the refund")
}

func TestRefundBillPaymentTwiceRefundsOnce(t *testing.T) {
	repo, gw, uc, _, p := billPayment(t)
	_, err := uc.RefundBillPayment(context.Background(), p.ID)
	require.NoError(t, err)

	repo.outbox = nil
	again, err := uc.RefundBillPayment(context.Background(), p.ID)
	require.NoError(t, err)
	require.Len(t, repo.outbox, 1, "a repeat stores the notice again")
	assert.Equal(t, "already_refunded", repo.outbox[0].event.(map[string]any)["result"])

	assert.Equal(t, domain.BillAlreadyRefunded, again.Outcome)
	assert.Equal(t, "rf-1", again.Payment.RefundReference, "the repeat still names the refund")
	assert.Equal(t, "cust-1", again.CustomerID)
	assert.Len(t, gw.refunds, 1)
}

// The status is read again under the lock: a refund that lands between the first read and the lock
// (another operator, or the cancel of an order) is found, not repeated.
func TestRefundBillPaymentReadsTheStatusUnderTheLock(t *testing.T) {
	repo, gw, uc, _, p := billPayment(t)
	repo.afterLock = func() {
		done := repo.payments[p.ID]
		done.Status, done.RefundReference = domain.PaymentRefunded, "rf-other"
		repo.payments[p.ID] = done
	}

	res, err := uc.RefundBillPayment(context.Background(), p.ID)
	require.NoError(t, err)

	assert.Equal(t, domain.BillAlreadyRefunded, res.Outcome)
	assert.Equal(t, "rf-other", res.Payment.RefundReference)
	assert.Empty(t, gw.refunds)
}

func TestRefundBillPaymentRefusals(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown and malformed ids", func(t *testing.T) {
		_, _, uc := setup()
		for _, id := range []string{"nope", "6f1c0e1e-8f0e-4a43-b9c4-6a7b8c9d0e1f"} {
			_, err := uc.RefundBillPayment(ctx, id)
			assert.ErrorIs(t, err, domain.ErrNotFound)
		}
	})
	t.Run("a checkout payment names no bill", func(t *testing.T) {
		_, gw, uc, p := authorized(t)
		_, err := uc.RefundBillPayment(ctx, p.ID)
		assert.ErrorIs(t, err, domain.ErrNotBillPayment)
		assert.Empty(t, gw.refunds)
	})
	t.Run("a declined payment", func(t *testing.T) {
		repo, gw, uc, _, p := billPayment(t)
		d := repo.payments[p.ID]
		d.Status = domain.PaymentDeclined
		repo.payments[p.ID] = d
		_, err := uc.RefundBillPayment(ctx, p.ID)
		assert.ErrorIs(t, err, domain.ErrNotRefundable)
		assert.Empty(t, gw.refunds)
	})
	t.Run("a voided payment", func(t *testing.T) {
		repo, _, uc, _, p := billPayment(t)
		d := repo.payments[p.ID]
		d.Status = domain.PaymentVoided
		repo.payments[p.ID] = d
		_, err := uc.RefundBillPayment(ctx, p.ID)
		assert.ErrorIs(t, err, domain.ErrNotRefundable)
	})
	t.Run("the gateway refuses", func(t *testing.T) {
		repo, gw, uc, _, p := billPayment(t)
		gw.refundResult = domain.RefundResult{DeclineReason: "NotSettled"}
		_, err := uc.RefundBillPayment(ctx, p.ID)
		assert.ErrorIs(t, err, domain.ErrRefundDeclined)
		assert.Equal(t, domain.PaymentDone, repo.payments[p.ID].Status)
	})
	t.Run("the gateway does not answer", func(t *testing.T) {
		repo, gw, uc, _, p := billPayment(t)
		gw.refundErr = errBoom
		_, err := uc.RefundBillPayment(ctx, p.ID)
		assert.ErrorIs(t, err, errBoom)
		assert.Equal(t, domain.PaymentDone, repo.payments[p.ID].Status, "nothing stored: the repeat asks again with the same key")
	})
}

func TestRefundBillPaymentStorageFailures(t *testing.T) {
	ctx := context.Background()
	for name, mutate := range map[string]func(r *fakeRepo, id string){
		"first read": func(r *fakeRepo, _ string) { r.fail["GetPayment"] = errBoom },
		"the lock":   func(r *fakeRepo, _ string) { r.fail["WithPaymentLock"] = errBoom },
		"read under the lock": func(r *fakeRepo, id string) {
			r.afterLock = func() { delete(r.payments, id) }
		},
		"account": func(r *fakeRepo, _ string) { r.fail["GetAccount"] = errBoom },
		"store":   func(r *fakeRepo, _ string) { r.fail["RefundPayment"] = errBoom },
		"notice":  func(r *fakeRepo, _ string) { r.fail["SaveOutboxEvent"] = errBoom },
		"notice of a repeat": func(r *fakeRepo, id string) {
			p := r.payments[id]
			p.Status = domain.PaymentRefunded
			r.payments[id] = p
			r.fail["SaveOutboxEvent"] = errBoom
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, _, uc, _, p := billPayment(t)
			mutate(repo, p.ID)
			_, err := uc.RefundBillPayment(ctx, p.ID)
			assert.Error(t, err)
		})
	}
}

// A commit that fails after the refund and its notice were written loses both: no notice for a
// refund that is not stored, and the repeat (same gateway key) stores them together.
func TestRefundBillPaymentLosesRefundAndNoticeTogether(t *testing.T) {
	repo, gw, uc, _, p := billPayment(t)
	repo.commitErr = errBoom

	_, err := uc.RefundBillPayment(context.Background(), p.ID)
	require.ErrorIs(t, err, errBoom)
	assert.Empty(t, repo.outbox)
	assert.Equal(t, domain.PaymentDone, repo.payments[p.ID].Status)

	res, err := uc.RefundBillPayment(context.Background(), p.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.BillRefunded, res.Outcome)
	assert.Len(t, repo.outbox, 1)
	assert.Equal(t, gw.refunds[0].IdempotencyKey, gw.refunds[1].IdempotencyKey, "the provider refunds once")
}
