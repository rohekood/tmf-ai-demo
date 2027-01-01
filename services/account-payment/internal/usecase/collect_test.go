package usecase

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
)

const collectBill = "22222222-2222-2222-2222-222222222222"

// billIssued is after the checkout (t0), when the customer's consent was given.
var billIssued = t0.Add(time.Hour)

func collectRequest() domain.CollectRequest {
	return domain.CollectRequest{CustomerID: "cust-1", BillID: collectBill, Currency: "EUR", AmountMinor: 3630, BillIssuedAt: billIssued}
}

// collectFixture is an active account of cust-1 that paid its checkout with method tok-1 and agreed,
// there, to be charged with it for later bills.
func collectFixture(t *testing.T) (*fakeRepo, *fakeGateway, *useCase, domain.Account) {
	t.Helper()
	repo, gw, uc := setup()
	acc, err := uc.CreateAccount(context.Background(), "cust-1", "", "")
	require.NoError(t, err)
	req := request(acc.ID)
	req.IdempotencyKey, req.PaymentMethodID = "saga-1", "tok-1"
	_, _, err = uc.CapturePayment(context.Background(), req)
	require.NoError(t, err)
	_, _, err = uc.RecordConsent(context.Background(), consentRequest("tok-1"))
	require.NoError(t, err)
	gw.calls = 0
	return repo, gw, uc, acc
}

func TestCollectBillChargesTheMethodOnFileOffSessionAndNamesTheBill(t *testing.T) {
	repo, gw, uc, acc := collectFixture(t)

	p, replayed, err := uc.CollectBill(context.Background(), collectRequest())
	require.NoError(t, err)

	assert.False(t, replayed)
	assert.Equal(t, 1, gw.calls)
	assert.Equal(t, domain.BillKeyFor(collectBill), p.IdempotencyKey)
	assert.Equal(t, collectBill, p.BillID)
	assert.Equal(t, acc.ID, p.AccountID)
	assert.Equal(t, "tok-1", p.PaymentMethodID, "the method of the checkout payment")
	assert.Equal(t, domain.PaymentDone, p.Status)
	assert.Equal(t, int64(3630), p.AmountMinor)
	assert.Contains(t, repo.payments, p.ID)
}

func TestCollectBillRepeatedChargesOnce(t *testing.T) {
	_, gw, uc, _ := collectFixture(t)
	first, _, err := uc.CollectBill(context.Background(), collectRequest())
	require.NoError(t, err)

	again, replayed, err := uc.CollectBill(context.Background(), collectRequest())

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first, again)
	assert.Equal(t, 1, gw.calls, "the gateway was asked once")
}

// A later checkout with another method changes the method on file; the bill already charged is
// answered as it was, not refused as a reused key.
func TestCollectBillReplayDoesNotDependOnTheMethodOnFile(t *testing.T) {
	repo, gw, uc, acc := collectFixture(t)
	first, _, err := uc.CollectBill(context.Background(), collectRequest())
	require.NoError(t, err)
	repo.payments["later"] = domain.Payment{ID: "later", AccountID: acc.ID, Status: domain.PaymentDone, PaymentMethodID: "tok-2", PaymentDate: t0.Add(time.Hour)}

	again, replayed, err := uc.CollectBill(context.Background(), collectRequest())

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, 1, gw.calls)
}

func TestCollectBillSameBillWithAnotherAmountOrCurrencyIsRefused(t *testing.T) {
	_, gw, uc, _ := collectFixture(t)
	_, _, err := uc.CollectBill(context.Background(), collectRequest())
	require.NoError(t, err)

	for name, mutate := range map[string]func(*domain.CollectRequest){
		"amount":   func(r *domain.CollectRequest) { r.AmountMinor++ },
		"currency": func(r *domain.CollectRequest) { r.Currency = "USD" },
	} {
		r := collectRequest()
		mutate(&r)
		_, _, err := uc.CollectBill(context.Background(), r)
		assert.ErrorIs(t, err, domain.ErrKeyReused, name)
	}
	assert.Equal(t, 1, gw.calls)
}

func TestCollectBillADeclineIsAStoredResultAndIsNotRetried(t *testing.T) {
	_, gw, uc, _ := collectFixture(t)
	gw.result = domain.GatewayResult{DeclineReason: "InsufficientFunds"}

	p, _, err := uc.CollectBill(context.Background(), collectRequest())
	require.NoError(t, err)
	assert.Equal(t, domain.PaymentDeclined, p.Status)
	assert.Equal(t, "InsufficientFunds", p.DeclineReason)

	gw.result = domain.GatewayResult{Approved: true, Reference: "ref-2"}
	again, replayed, err := uc.CollectBill(context.Background(), collectRequest())
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, domain.PaymentDeclined, again.Status, "the bill's one attempt stands")
	assert.Equal(t, 1, gw.calls)
}

func TestCollectBillRefusals(t *testing.T) {
	t.Run("invalid request", func(t *testing.T) {
		_, gw, uc, _ := collectFixture(t)
		for name, r := range map[string]domain.CollectRequest{
			"no customer":   {BillID: collectBill, Currency: "EUR", AmountMinor: 1, BillIssuedAt: billIssued},
			"bad bill":      {CustomerID: "cust-1", BillID: "nope", Currency: "EUR", AmountMinor: 1, BillIssuedAt: billIssued},
			"no issue time": {CustomerID: "cust-1", BillID: collectBill, Currency: "EUR", AmountMinor: 3630},
		} {
			_, _, err := uc.CollectBill(context.Background(), r)
			assert.ErrorIs(t, err, domain.ErrInvalid, name)
		}
		bad := collectRequest()
		bad.AmountMinor = 0
		_, _, err := uc.CollectBill(context.Background(), bad)
		assert.ErrorIs(t, err, domain.ErrInvalid, "an amount the gateway should never see")
		assert.Zero(t, gw.calls)
	})
	t.Run("no account", func(t *testing.T) {
		_, _, uc := setup()
		_, _, err := uc.CollectBill(context.Background(), collectRequest())
		assert.ErrorIs(t, err, domain.ErrUnknownAccount)
	})
	t.Run("no payment method on file", func(t *testing.T) {
		_, gw, uc := setup()
		_, err := uc.CreateAccount(context.Background(), "cust-1", "", "")
		require.NoError(t, err)
		_, _, err = uc.CollectBill(context.Background(), collectRequest())
		assert.ErrorIs(t, err, domain.ErrNoPaymentMethod)
		assert.Zero(t, gw.calls)
	})
	t.Run("only declined payments", func(t *testing.T) {
		repo, gw, uc, acc := collectFixture(t)
		repo.payments = map[string]domain.Payment{"d": {ID: "d", AccountID: acc.ID, Status: domain.PaymentDeclined, PaymentMethodID: "tok-x"}}
		_, _, err := uc.CollectBill(context.Background(), collectRequest())
		assert.ErrorIs(t, err, domain.ErrNoPaymentMethod, "a declined payment proves nothing of the method")
		assert.Zero(t, gw.calls)
	})
	t.Run("an account that is not active takes no new charge", func(t *testing.T) {
		repo, gw, uc, acc := collectFixture(t)
		a := repo.accounts[acc.ID]
		a.State = domain.AccountInactive
		repo.accounts[acc.ID] = a
		_, _, err := uc.CollectBill(context.Background(), collectRequest())
		assert.ErrorIs(t, err, domain.ErrAccountNotActive)
		assert.Zero(t, gw.calls)
	})
	t.Run("a stored payment is replayed although the account is not active now", func(t *testing.T) {
		repo, gw, uc, acc := collectFixture(t)
		_, _, err := uc.CollectBill(context.Background(), collectRequest())
		require.NoError(t, err)
		a := repo.accounts[acc.ID]
		a.State = domain.AccountClosed
		repo.accounts[acc.ID] = a
		_, replayed, err := uc.CollectBill(context.Background(), collectRequest())
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, 1, gw.calls)
	})
	t.Run("a gateway that does not answer stores nothing: the next call asks again", func(t *testing.T) {
		repo, gw, uc, _ := collectFixture(t)
		before := len(repo.payments)
		gw.err = errBoom
		_, _, err := uc.CollectBill(context.Background(), collectRequest())
		assert.ErrorIs(t, err, errBoom)
		assert.Len(t, repo.payments, before)
		gw.err = nil
		p, replayed, err := uc.CollectBill(context.Background(), collectRequest())
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, domain.PaymentDone, p.Status)
	})
}

func TestCollectBillStorageFailures(t *testing.T) {
	for _, method := range []string{"ListAccounts", "WithPaymentLock", "GetPaymentByKey", "PaymentMethodOnFile", "ConsentsFor"} {
		t.Run(method, func(t *testing.T) {
			repo, gw, uc, _ := collectFixture(t)
			repo.fail[method] = errBoom
			_, _, err := uc.CollectBill(context.Background(), collectRequest())
			assert.ErrorIs(t, err, errBoom)
			assert.Zero(t, gw.calls)
		})
	}
}

// Two collections of one bill racing (two replicas) charge once: the lock serialises them and the
// second finds the first's payment. The fake lock is a mutex per key, like the advisory lock.
func TestCollectBillConcurrentCallsChargeOnce(t *testing.T) {
	repo, gw, uc, _ := collectFixture(t)
	mu := &sync.Mutex{}
	repo.lock = mu
	var wg sync.WaitGroup
	results := make(chan domain.Payment, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, _, err := uc.CollectBill(context.Background(), collectRequest())
			assert.NoError(t, err)
			results <- p
		}()
	}
	wg.Wait()
	close(results)
	ids := map[string]bool{}
	for p := range results {
		ids[p.ID] = true
	}
	assert.Len(t, ids, 1)
	assert.Equal(t, 1, gw.calls)
}
