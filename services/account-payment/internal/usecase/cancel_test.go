package usecase

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
)

// authorized books and captures the saga's payment for a customer with an account.
func authorized(t *testing.T) (*fakeRepo, *fakeGateway, *useCase, domain.Payment) {
	t.Helper()
	repo, gw, uc := setup()
	ctx := context.Background()
	acc, err := uc.CreateAccount(ctx, "cust-1", "", "")
	require.NoError(t, err)
	res, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)
	require.True(t, res.Authorized)
	p, err := repo.GetPaymentByKey(ctx, acc.ID, sagaID)
	require.NoError(t, err)
	return repo, gw, uc, p
}

func TestCancelSagaPaymentRefundsACapturedPaymentInFull(t *testing.T) {
	repo, gw, uc, p := authorized(t)
	ctx := context.Background()

	res, err := uc.CancelSagaPayment(ctx, sagaID, "OrderCancelled")
	require.NoError(t, err)

	assert.Equal(t, domain.CancelRefunded, res.Outcome)
	assert.Equal(t, []domain.RefundRequest{{
		AccountID: p.AccountID, IdempotencyKey: "refund-" + p.ID, PaymentReference: "ref-1",
		Currency: "EUR", AmountMinor: 3630, Reason: "OrderCancelled",
	}}, gw.refunds, "the whole capture, under a key derived from the payment, never a void")
	assert.Empty(t, gw.voided, "a captured payment is refunded, not voided")
	stored, _ := repo.GetPayment(ctx, p.ID)
	assert.Equal(t, domain.PaymentRefunded, stored.Status)
	assert.Equal(t, "rf-1", stored.RefundReference)
	assert.Equal(t, t0, stored.RefundedAt)
	assert.Equal(t, stored, res.Payment)
	assert.False(t, repo.voids[sagaID], "the saga is not marked voided: its payment exists")
}

// A redelivered event, and the saga's compensation arriving after the cancel, give nothing back twice.
func TestCancelSagaPaymentRedeliveryRefundsOnce(t *testing.T) {
	repo, gw, uc, p := authorized(t)
	ctx := context.Background()
	_, err := uc.CancelSagaPayment(ctx, sagaID, "OrderCancelled")
	require.NoError(t, err)

	again, err := uc.CancelSagaPayment(ctx, sagaID, "OrderCancelled")
	require.NoError(t, err)
	assert.Equal(t, domain.CancelAlreadyRefunded, again.Outcome)
	assert.Equal(t, "rf-1", again.Payment.RefundReference, "the redelivered answer still names the refund")
	assert.Len(t, gw.refunds, 1)

	void, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultAlreadyVoided, void, "the compensation after the cancel finds the money already back")
	assert.Empty(t, gw.voided)
	stored, _ := repo.GetPayment(ctx, p.ID)
	assert.Equal(t, domain.PaymentRefunded, stored.Status, "and the refund is not turned into a void")
}

// pocv's compensation voids first, then the order's cancel arrives: no refund of money already back.
func TestCancelSagaPaymentAfterTheCompensationVoidRefundsNothing(t *testing.T) {
	_, gw, uc, _ := authorized(t)
	ctx := context.Background()
	_, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
	require.NoError(t, err)

	res, err := uc.CancelSagaPayment(ctx, sagaID, "OrderCancelled")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultAlreadyVoided, res.Outcome)
	assert.Empty(t, gw.refunds)
	assert.Len(t, gw.voided, 1)
}

// The cancel overtakes the capture: nothing to refund yet, so the saga is remembered as voided and
// the capture that follows is declined instead of taking money for a cancelled order.
func TestCancelSagaPaymentBeforeTheCaptureDeclinesTheLateCapture(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")

	res, err := uc.CancelSagaPayment(ctx, sagaID, "OrderCancelled")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultNotAuthorized, res.Outcome)
	assert.True(t, repo.voids[sagaID])
	assert.Empty(t, gw.refunds)

	late, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)
	assert.Equal(t, domain.SagaPaymentResult{Reason: domain.DeclineSagaVoided}, late)
	assert.Zero(t, gw.calls, "the gateway is never asked to capture")
	_, err = repo.GetPaymentByKey(ctx, acc.ID, sagaID)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	again, err := uc.CancelSagaPayment(ctx, sagaID, "OrderCancelled")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultNotAuthorized, again.Outcome, "a redelivery changes nothing")
}

func TestCancelSagaPaymentOfADeclinedPaymentMovesNoMoney(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	_, _ = uc.CreateAccount(ctx, "cust-1", "", "")
	gw.result = domain.GatewayResult{DeclineReason: domain.DeclineMethodDeclined}
	_, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)

	res, err := uc.CancelSagaPayment(ctx, sagaID, "OrderCancelled")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultNotAuthorized, res.Outcome)
	assert.Empty(t, gw.refunds)
	assert.True(t, repo.voids[sagaID])
}

// Several payments under one key (a REST caller reusing a saga id): the done one is refunded
// whichever position it has, and an already refunded one never hides it.
func TestCancelSagaPaymentWithSeveralPaymentsOfTheKey(t *testing.T) {
	add := func(repo *fakeRepo, acct, status string) {
		req := domain.CaptureRequest{AccountID: acct, IdempotencyKey: sagaID, PaymentMethodID: "pm", Currency: "EUR", AmountMinor: 100}
		p := domain.NewPayment(req, domain.GatewayResult{Approved: true, Reference: "r-" + acct}, t0)
		p.Status = status
		repo.payments[p.ID] = p
	}
	for name, order := range map[string][2]string{
		"refunded first": {domain.PaymentRefunded, domain.PaymentDone},
		"done first":     {domain.PaymentDone, domain.PaymentRefunded},
	} {
		t.Run(name, func(t *testing.T) {
			repo, gw, uc := setup()
			add(repo, "acct-a", order[0])
			add(repo, "acct-b", order[1])
			res, err := uc.CancelSagaPayment(context.Background(), sagaID, "OrderCancelled")
			require.NoError(t, err)
			assert.Equal(t, domain.CancelRefunded, res.Outcome)
			require.Len(t, gw.refunds, 1)
			assert.Equal(t, "r-acct-"+map[string]string{"refunded first": "b", "done first": "a"}[name], gw.refunds[0].PaymentReference)
		})
	}
	t.Run("only refunded ones", func(t *testing.T) {
		repo, gw, uc := setup()
		add(repo, "acct-a", domain.PaymentRefunded)
		add(repo, "acct-b", domain.PaymentRefunded)
		res, err := uc.CancelSagaPayment(context.Background(), sagaID, "OrderCancelled")
		require.NoError(t, err)
		assert.Equal(t, domain.CancelAlreadyRefunded, res.Outcome)
		assert.Empty(t, gw.refunds)
	})
}

func TestCancelSagaPaymentFailures(t *testing.T) {
	t.Run("bad saga id", func(t *testing.T) {
		_, _, uc := setup()
		_, err := uc.CancelSagaPayment(context.Background(), " ", "r")
		assert.ErrorIs(t, err, domain.ErrInvalid)
	})
	for name, fail := range map[string]string{"lock": "WithPaymentLock", "list": "ListPaymentsByKey", "store": "RefundPayment"} {
		t.Run(name, func(t *testing.T) {
			repo, _, uc, _ := authorized(t)
			repo.fail[fail] = errBoom
			_, err := uc.CancelSagaPayment(context.Background(), sagaID, "r")
			assert.ErrorIs(t, err, errBoom)
		})
	}
	t.Run("record void", func(t *testing.T) {
		repo, _, uc := setup()
		repo.fail["RecordVoid"] = errBoom
		_, err := uc.CancelSagaPayment(context.Background(), sagaID, "r")
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("gateway does not answer, then does", func(t *testing.T) {
		repo, gw, uc, p := authorized(t)
		ctx := context.Background()
		gw.refundErr = errBoom
		_, err := uc.CancelSagaPayment(ctx, sagaID, "r")
		assert.ErrorIs(t, err, errBoom)
		stored, _ := repo.GetPayment(ctx, p.ID)
		assert.Equal(t, domain.PaymentDone, stored.Status, "still captured: the retry refunds it")

		gw.refundErr = nil
		res, err := uc.CancelSagaPayment(ctx, sagaID, "r")
		require.NoError(t, err)
		assert.Equal(t, domain.CancelRefunded, res.Outcome)
		require.Len(t, gw.refunds, 2)
		assert.Equal(t, gw.refunds[0].IdempotencyKey, gw.refunds[1].IdempotencyKey, "the retry asks with the same key, so the provider refunds once")
	})
	t.Run("storing fails after the gateway refunded", func(t *testing.T) {
		repo, gw, uc, _ := authorized(t)
		ctx := context.Background()
		repo.fail["RefundPayment"] = errBoom
		_, err := uc.CancelSagaPayment(ctx, sagaID, "r")
		require.ErrorIs(t, err, errBoom)
		delete(repo.fail, "RefundPayment")
		res, err := uc.CancelSagaPayment(ctx, sagaID, "r")
		require.NoError(t, err)
		assert.Equal(t, domain.CancelRefunded, res.Outcome)
		require.Len(t, gw.refunds, 2)
		assert.Equal(t, gw.refunds[0].IdempotencyKey, gw.refunds[1].IdempotencyKey)
	})
	t.Run("gateway refuses", func(t *testing.T) {
		repo, gw, uc, p := authorized(t)
		gw.refundResult = domain.RefundResult{DeclineReason: domain.DeclineRefundExceedsCapture}
		_, err := uc.CancelSagaPayment(context.Background(), sagaID, "r")
		require.ErrorIs(t, err, domain.ErrRefundDeclined)
		assert.Contains(t, err.Error(), domain.DeclineRefundExceedsCapture)
		stored, _ := repo.GetPayment(context.Background(), p.ID)
		assert.Equal(t, domain.PaymentDone, stored.Status, "nothing is recorded as refunded")
	})
}

// Every gateway call runs under the use case's deadline, because it runs inside the payment lock's
// transaction: a gateway that never answers fails the call instead of holding the lock.
func TestGatewayCallsAreBoundedByTheTimeout(t *testing.T) {
	t.Run("refund", func(t *testing.T) {
		repo, gw, uc, p := authorized(t)
		uc.gatewayTimeout = 20 * time.Millisecond
		gw.hang = true
		start := time.Now()
		_, err := uc.CancelSagaPayment(context.Background(), sagaID, "r")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 5*time.Second)
		stored, _ := repo.GetPayment(context.Background(), p.ID)
		assert.Equal(t, domain.PaymentDone, stored.Status)
	})
	t.Run("void", func(t *testing.T) {
		_, gw, uc, _ := authorized(t)
		uc.gatewayTimeout = 20 * time.Millisecond
		gw.hang = true
		_, err := uc.VoidSagaPayment(context.Background(), sagaID, "r")
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("capture", func(t *testing.T) {
		repo, gw, uc := setup()
		_, _ = uc.CreateAccount(context.Background(), "cust-1", "", "")
		uc.gatewayTimeout = 20 * time.Millisecond
		gw.hang = true
		_, err := uc.AuthorizeSagaPayment(context.Background(), sagaPayment("cust-1"))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Empty(t, repo.payments, "a call cut off by the deadline stores nothing")
	})
}

func TestWithGatewayTimeout(t *testing.T) {
	assert.Equal(t, DefaultGatewayTimeout, New(newFakeRepo(), &fakeGateway{}).(*useCase).gatewayTimeout)
	assert.Equal(t, 3*time.Second, New(newFakeRepo(), &fakeGateway{}, WithGatewayTimeout(3*time.Second)).(*useCase).gatewayTimeout)
	for _, d := range []time.Duration{0, -time.Second} {
		assert.Equal(t, DefaultGatewayTimeout, New(newFakeRepo(), &fakeGateway{}, WithGatewayTimeout(d)).(*useCase).gatewayTimeout, fmt.Sprint(d))
	}
}
