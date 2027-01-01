package usecase

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
)

const sagaID = "6f1c0e1e-8f0e-4a43-b9c4-6a7b8c9d0e1f"

func sagaPayment(customerID string) domain.SagaPayment {
	return domain.SagaPayment{
		SagaID: sagaID, CustomerID: customerID, Currency: "EUR", AmountMinor: 3630,
		PaymentMethodID: "tok_visa_mock", Description: "Checkout of cart c1",
	}
}

func TestAuthorizeSagaPaymentCapturesWithTheSagaIdAsTheKey(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")

	res, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)
	assert.Equal(t, domain.SagaPaymentResult{Authorized: true, TransactionID: "ref-1"}, res)
	stored, err := repo.GetPaymentByKey(ctx, acc.ID, sagaID)
	require.NoError(t, err, "the payment is stored under the saga id")
	assert.Equal(t, domain.PaymentDone, stored.Status)
	assert.EqualValues(t, 3630, stored.AmountMinor)
	assert.Equal(t, "Checkout of cart c1", stored.Description)

	again, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)
	assert.Equal(t, res, again, "a redelivered command gets the first answer")
	assert.Equal(t, 1, gw.calls, "and captures nothing more")
}

func TestAuthorizeSagaPaymentDeclines(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, repo *fakeRepo, gw *fakeGateway, uc *useCase)
		mutate  func(p *domain.SagaPayment)
		reason  string
	}{
		"no billing account": {mutate: func(p *domain.SagaPayment) { p.CustomerID = "nobody" }, reason: domain.DeclineNoBillingAccount},
		"no customer":        {mutate: func(p *domain.SagaPayment) { p.CustomerID = " " }, reason: domain.DeclineNoBillingAccount},
		"gateway decline": {
			prepare: func(_ *testing.T, _ *fakeRepo, gw *fakeGateway, _ *useCase) {
				gw.result = domain.GatewayResult{Reference: "r", DeclineReason: domain.DeclineAboveThreshold}
			},
			reason: domain.DeclineAboveThreshold,
		},
		"inactive account": {
			prepare: func(t *testing.T, _ *fakeRepo, _ *fakeGateway, uc *useCase) {
				_, err := uc.SyncCustomer(context.Background(), "cust-1", "", "Suspended")
				require.NoError(t, err)
			},
			reason: domain.DeclineAccountNotActive,
		},
		"closed account": {
			prepare: func(t *testing.T, _ *fakeRepo, _ *fakeGateway, uc *useCase) {
				_, err := uc.SyncCustomer(context.Background(), "cust-1", "", "Closed")
				require.NoError(t, err)
			},
			reason: domain.DeclineAccountNotActive,
		},
		"invalid request":   {mutate: func(p *domain.SagaPayment) { p.Currency = "eur" }, reason: domain.DeclineInvalidRequest},
		"no payment method": {mutate: func(p *domain.SagaPayment) { p.PaymentMethodID = "" }, reason: domain.DeclineInvalidRequest},
		"saga already voided": {
			prepare: func(t *testing.T, _ *fakeRepo, _ *fakeGateway, uc *useCase) {
				_, err := uc.VoidSagaPayment(context.Background(), sagaID, "SagaTimedOut")
				require.NoError(t, err)
			},
			reason: domain.DeclineSagaVoided,
		},
		"saga id with another request": {
			prepare: func(t *testing.T, repo *fakeRepo, _ *fakeGateway, uc *useCase) {
				acc := accountOf(t, uc, "cust-1")
				other := domain.CaptureRequest{AccountID: acc.ID, IdempotencyKey: sagaID, PaymentMethodID: "x", Currency: "EUR", AmountMinor: 1}
				repo.payments["p"] = domain.NewPayment(other, domain.GatewayResult{Approved: true}, t0)
			},
			reason: domain.DeclineKeyReused,
		},
		"payment voided some other way": {
			prepare: func(t *testing.T, repo *fakeRepo, _ *fakeGateway, uc *useCase) {
				acc := accountOf(t, uc, "cust-1")
				req := domain.CaptureRequest{
					AccountID: acc.ID, IdempotencyKey: sagaID, Name: "Checkout", Description: "Checkout of cart c1",
					PaymentMethodID: "tok_visa_mock", Currency: "EUR", AmountMinor: 3630,
				}
				p := domain.NewPayment(req, domain.GatewayResult{Approved: true, Reference: "r"}, t0)
				p.Status = domain.PaymentVoided
				repo.payments["p"] = p
			},
			reason: domain.DeclineSagaVoided,
		},
	} {
		t.Run(name, func(t *testing.T) {
			repo, gw, uc := setup()
			ctx := context.Background()
			_, err := uc.CreateAccount(ctx, "cust-1", "", "")
			require.NoError(t, err)
			if tc.prepare != nil {
				tc.prepare(t, repo, gw, uc)
			}
			p := sagaPayment("cust-1")
			if tc.mutate != nil {
				tc.mutate(&p)
			}
			callsBefore := gw.calls

			res, err := uc.AuthorizeSagaPayment(ctx, p)
			require.NoError(t, err, "a refusal is a result, not an error")
			assert.Equal(t, domain.SagaPaymentResult{Reason: tc.reason}, res)
			if tc.reason != domain.DeclineAboveThreshold {
				assert.Equal(t, callsBefore, gw.calls, "no money was asked for")
			}
		})
	}
}

func TestAuthorizeSagaPaymentOfAFreeCartCapturesNothing(t *testing.T) {
	repo, gw, uc := setup()
	p := sagaPayment("nobody")
	p.AmountMinor = 0
	res, err := uc.AuthorizeSagaPayment(context.Background(), p)
	require.NoError(t, err)
	assert.Equal(t, domain.SagaPaymentResult{Authorized: true, TransactionID: "free-" + sagaID}, res)
	assert.Zero(t, gw.calls)
	assert.Empty(t, repo.payments, "a free cart stores no payment and needs no billing account")
}

func TestAuthorizeSagaPaymentRefusesABadSagaId(t *testing.T) {
	_, _, uc := setup()
	p := sagaPayment("cust-1")
	p.SagaID = "has space"
	_, err := uc.AuthorizeSagaPayment(context.Background(), p)
	assert.ErrorIs(t, err, domain.ErrInvalid)
}

func TestAuthorizeSagaPaymentPassesInfrastructureFailuresThrough(t *testing.T) {
	for name, fail := range map[string]string{
		"lock":     "WithPaymentLock",
		"voided":   "IsVoided",
		"accounts": "ListAccounts",
		"payment":  "GetPaymentByKey",
		"save":     "SavePayment",
	} {
		t.Run(name, func(t *testing.T) {
			repo, _, uc := setup()
			_, err := uc.CreateAccount(context.Background(), "cust-1", "", "")
			require.NoError(t, err)
			repo.fail[fail] = errBoom
			_, err = uc.AuthorizeSagaPayment(context.Background(), sagaPayment("cust-1"))
			assert.ErrorIs(t, err, errBoom)
		})
	}
	t.Run("gateway", func(t *testing.T) {
		_, gw, uc := setup()
		_, err := uc.CreateAccount(context.Background(), "cust-1", "", "")
		require.NoError(t, err)
		gw.err = errBoom
		_, err = uc.AuthorizeSagaPayment(context.Background(), sagaPayment("cust-1"))
		assert.ErrorIs(t, err, errBoom, "a gateway that does not answer is retried, not declined")
	})
}

func TestVoidSagaPaymentGivesBackACapturedPaymentOnce(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
	_, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)

	result, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultVoided, result)
	assert.Equal(t, []string{"ref-1"}, gw.voided)
	stored, _ := repo.GetPaymentByKey(ctx, acc.ID, sagaID)
	assert.Equal(t, domain.PaymentVoided, stored.Status)
	assert.Equal(t, t0, stored.VoidedAt)

	again, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultAlreadyVoided, again, "a repeated void changes nothing and is still answered")
	assert.Len(t, gw.voided, 1, "the money is given back once")
}

func TestVoidSagaPaymentWithNothingToVoid(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	_, err := uc.CreateAccount(ctx, "cust-1", "", "")
	require.NoError(t, err)

	result, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultNotAuthorized, result, "an unknown saga is a no-op that is answered")
	assert.True(t, repo.voids[sagaID], "but it is remembered")

	// A declined payment captured nothing.
	other := "another-saga"
	gw.result = domain.GatewayResult{Reference: "r", DeclineReason: domain.DeclineMethodDeclined}
	p := sagaPayment("cust-1")
	p.SagaID = other
	res, err := uc.AuthorizeSagaPayment(ctx, p)
	require.NoError(t, err)
	require.False(t, res.Authorized)
	result, err = uc.VoidSagaPayment(ctx, other, "SagaTimedOut")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultNotAuthorized, result)
	assert.Empty(t, gw.voided)
}

// The overtaking case: the void reaches the service before the authorisation (or while a late
// authorisation is still queued). The authorisation must not capture money for a saga that gave up.
func TestALateAuthorizeAfterAVoidLeavesNoMoneyCaptured(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")

	result, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultNotAuthorized, result)

	res, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)
	assert.Equal(t, domain.SagaPaymentResult{Reason: domain.DeclineSagaVoided}, res)
	assert.Zero(t, gw.calls, "the gateway is never asked")
	_, err = repo.GetPaymentByKey(ctx, acc.ID, sagaID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "no payment row either")
}

// The other order: the authorisation lands after the timeout's void was answered not_authorized
// only because it had not been processed yet; the saga's void for the late reply gives it back.
func TestAnAuthorizeThenALateVoidGivesTheMoneyBack(t *testing.T) {
	_, gw, uc := setup()
	ctx := context.Background()
	_, _ = uc.CreateAccount(ctx, "cust-1", "", "")
	res, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
	require.NoError(t, err)
	require.True(t, res.Authorized)

	result, err := uc.VoidSagaPayment(ctx, sagaID, "SagaTimedOut")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultVoided, result)
	assert.Equal(t, []string{"ref-1"}, gw.voided)
}

func TestVoidSagaPaymentFailures(t *testing.T) {
	t.Run("bad saga id", func(t *testing.T) {
		_, _, uc := setup()
		_, err := uc.VoidSagaPayment(context.Background(), "", "r")
		assert.ErrorIs(t, err, domain.ErrInvalid)
	})
	for name, fail := range map[string]string{
		"lock": "WithPaymentLock", "record": "RecordVoid", "list": "ListPaymentsByKey", "update": "VoidPayment",
	} {
		t.Run(name, func(t *testing.T) {
			repo, _, uc := setup()
			ctx := context.Background()
			_, _ = uc.CreateAccount(ctx, "cust-1", "", "")
			_, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
			require.NoError(t, err)
			repo.fail[fail] = errBoom
			_, err = uc.VoidSagaPayment(ctx, sagaID, "r")
			assert.ErrorIs(t, err, errBoom)
		})
	}
	t.Run("gateway", func(t *testing.T) {
		repo, gw, uc := setup()
		ctx := context.Background()
		acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
		_, err := uc.AuthorizeSagaPayment(ctx, sagaPayment("cust-1"))
		require.NoError(t, err)
		gw.voidErr = errBoom
		_, err = uc.VoidSagaPayment(ctx, sagaID, "r")
		assert.ErrorIs(t, err, errBoom)
		stored, _ := repo.GetPaymentByKey(ctx, acc.ID, sagaID)
		assert.Equal(t, domain.PaymentDone, stored.Status, "still captured: the retry voids it")

		gw.voidErr = nil
		result, err := uc.VoidSagaPayment(ctx, sagaID, "r")
		require.NoError(t, err)
		assert.Equal(t, domain.VoidResultVoided, result)
	})
}

// Two payments with one key on different accounts (a REST caller reusing a saga id): all are voided.
func TestVoidSagaPaymentVoidsEveryPaymentOfTheKey(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	for _, acct := range []string{"acct-a", "acct-b"} {
		req := domain.CaptureRequest{AccountID: acct, IdempotencyKey: sagaID, PaymentMethodID: "pm", Currency: "EUR", AmountMinor: 100}
		p := domain.NewPayment(req, domain.GatewayResult{Approved: true, Reference: "r-" + acct}, t0)
		repo.payments[p.ID] = p
	}
	// One of them already voided earlier: the result is still voided for the other.
	voidedReq := domain.CaptureRequest{AccountID: "acct-z", IdempotencyKey: sagaID, PaymentMethodID: "pm", Currency: "EUR", AmountMinor: 100}
	pv := domain.NewPayment(voidedReq, domain.GatewayResult{Approved: true, Reference: "r-z"}, t0)
	pv.Status = domain.PaymentVoided
	repo.payments[pv.ID] = pv

	result, err := uc.VoidSagaPayment(ctx, sagaID, "r")
	require.NoError(t, err)
	assert.Equal(t, domain.VoidResultVoided, result)
	assert.ElementsMatch(t, []string{"r-acct-a", "r-acct-b"}, gw.voided)
}
