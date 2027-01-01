package usecase

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
)

func consentRequest(method string) domain.ConsentRequest {
	return domain.ConsentRequest{CustomerID: "cust-1", PaymentMethodRef: method, TextVersion: "recurring-charge-v1", Channel: domain.ChannelWeb, OrderID: "order-1"}
}

// paidAccount creates the customer's account with a captured payment made with the method, the proof
// that the method is the account's own.
func paidAccount(repo *fakeRepo, uc *useCase, customerID, method string) (domain.Account, error) {
	acc, err := uc.CreateAccount(context.Background(), customerID, "", "")
	if err != nil {
		return acc, err
	}
	repo.payments["paid-"+acc.ID+method] = domain.Payment{ID: "paid-" + acc.ID + method, AccountID: acc.ID,
		PaymentMethodID: method, Status: domain.PaymentDone, PaymentDate: t0}
	return acc, nil
}

func TestRecordConsentStoresTheProofWithTheServersClock(t *testing.T) {
	repo, _, uc := setup()
	acc, err := paidAccount(repo, uc, "cust-1", "tok-1")
	require.NoError(t, err)

	c, created, err := uc.RecordConsent(context.Background(), consentRequest("tok-1"))

	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, acc.ID, c.AccountID)
	assert.Equal(t, "cust-1", c.CustomerID)
	assert.Equal(t, "tok-1", c.PaymentMethodRef)
	assert.Equal(t, "recurring-charge-v1", c.TextVersion)
	assert.Equal(t, "order-1", c.OrderID)
	assert.Equal(t, domain.ChannelWeb, c.Channel)
	assert.Equal(t, t0, c.GivenAt, "the time is the service's clock: there is no field to backdate it")
	assert.True(t, c.Active())
	assert.Contains(t, repo.consents, c.ID)
}

func TestRecordConsentRepeatedIsTheSameConsent(t *testing.T) {
	repo, _, uc := setup()
	_, err := paidAccount(repo, uc, "cust-1", "tok-1")
	require.NoError(t, err)
	first, _, err := uc.RecordConsent(context.Background(), consentRequest("tok-1"))
	require.NoError(t, err)

	again, created, err := uc.RecordConsent(context.Background(), consentRequest("tok-1"))

	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, "cust-1", again.CustomerID)
	assert.Len(t, repo.consents, 1)
}

func TestRecordConsentForAMethodTheAccountNeverPaidWithIsRefused(t *testing.T) {
	repo, _, uc := setup()
	_, err := paidAccount(repo, uc, "cust-1", "tok-1")
	require.NoError(t, err)
	other, err := paidAccount(repo, uc, "cust-2", "tok-other")
	require.NoError(t, err)
	repo.payments["declined"] = domain.Payment{ID: "declined", AccountID: other.ID, PaymentMethodID: "tok-declined", Status: domain.PaymentDeclined}

	// cust-1 names cust-2's token: the authorisation gap this refuses.
	_, _, err = uc.RecordConsent(context.Background(), consentRequest("tok-other"))
	assert.ErrorIs(t, err, domain.ErrUnknownPaymentMethod)
	assert.Empty(t, repo.consents, "nothing is recorded")
	_, _, err = uc.RecordConsent(context.Background(), consentRequest("tok-never"))
	assert.ErrorIs(t, err, domain.ErrUnknownPaymentMethod)
	declined := consentRequest("tok-declined")
	declined.CustomerID = "cust-2"
	_, _, err = uc.RecordConsent(context.Background(), declined)
	assert.ErrorIs(t, err, domain.ErrUnknownPaymentMethod, "a declined payment does not make the method the account's")
	_, _, err = uc.RecordConsent(context.Background(), consentRequest("tok-1"))
	assert.NoError(t, err)
}

func TestRecordConsentRefusals(t *testing.T) {
	t.Run("invalid", func(t *testing.T) {
		_, _, uc := setup()
		bad := consentRequest("tok-1")
		bad.Channel = "carrier-pigeon"
		_, _, err := uc.RecordConsent(context.Background(), bad)
		assert.ErrorIs(t, err, domain.ErrInvalid)
	})
	t.Run("no account", func(t *testing.T) {
		_, _, uc := setup()
		_, _, err := uc.RecordConsent(context.Background(), consentRequest("tok-1"))
		assert.ErrorIs(t, err, domain.ErrUnknownAccount)
	})
	for _, method := range []string{"ListAccounts", "HasPaymentMethod", "SaveConsent"} {
		t.Run(method, func(t *testing.T) {
			repo, _, uc := setup()
			_, err := paidAccount(repo, uc, "cust-1", "tok-1")
			require.NoError(t, err)
			repo.fail[method] = errBoom
			_, _, err = uc.RecordConsent(context.Background(), consentRequest("tok-1"))
			assert.ErrorIs(t, err, errBoom)
		})
	}
}

func TestWithdrawConsentKeepsTheRowAndIsIdempotent(t *testing.T) {
	repo, _, uc := setup()
	_, err := paidAccount(repo, uc, "cust-1", "tok-1")
	require.NoError(t, err)
	c, _, err := uc.RecordConsent(context.Background(), consentRequest("tok-1"))
	require.NoError(t, err)
	uc.now = func() time.Time { return t0.Add(time.Hour) }

	w, changed, err := uc.WithdrawConsent(context.Background(), c.ID)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.False(t, w.Active())
	assert.Equal(t, t0.Add(time.Hour), w.WithdrawnAt)
	assert.Equal(t, "cust-1", w.CustomerID)

	uc.now = func() time.Time { return t0.Add(2 * time.Hour) }
	again, changed, err := uc.WithdrawConsent(context.Background(), c.ID)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, w.WithdrawnAt, again.WithdrawnAt, "the first withdrawal's time stands")
	assert.Len(t, repo.consents, 1, "the proof is kept")
}

func TestWithdrawAndGetConsentRefusals(t *testing.T) {
	_, _, uc := setup()
	for _, id := range []string{"nope", "33333333-3333-3333-3333-333333333333"} {
		_, _, err := uc.WithdrawConsent(context.Background(), id)
		assert.ErrorIs(t, err, domain.ErrNotFound, id)
		_, err = uc.GetConsent(context.Background(), id)
		assert.ErrorIs(t, err, domain.ErrNotFound, id)
	}
	for _, method := range []string{"WithdrawConsent", "GetConsent"} {
		t.Run(method, func(t *testing.T) {
			repo, _, uc := setup()
			_, err := paidAccount(repo, uc, "cust-1", "tok-1")
			require.NoError(t, err)
			c, _, err := uc.RecordConsent(context.Background(), consentRequest("tok-1"))
			require.NoError(t, err)
			repo.fail[method] = errBoom
			_, _, err = uc.WithdrawConsent(context.Background(), c.ID)
			assert.ErrorIs(t, err, errBoom)
		})
	}
	t.Run("the account cannot be read", func(t *testing.T) {
		repo, _, uc := setup()
		_, err := paidAccount(repo, uc, "cust-1", "tok-1")
		require.NoError(t, err)
		c, _, err := uc.RecordConsent(context.Background(), consentRequest("tok-1"))
		require.NoError(t, err)
		repo.fail["GetAccount"] = errBoom
		_, err = uc.GetConsent(context.Background(), c.ID)
		assert.ErrorIs(t, err, errBoom)
		_, err = uc.ListConsents(context.Background(), "", 0, 10)
		assert.ErrorIs(t, err, errBoom)
	})
}

func TestListConsentsByCustomer(t *testing.T) {
	repo, _, uc := setup()
	for _, id := range []string{"cust-1", "cust-2"} {
		_, err := paidAccount(repo, uc, id, "tok-1")
		require.NoError(t, err)
		r := consentRequest("tok-1")
		r.CustomerID = id
		_, _, err = uc.RecordConsent(context.Background(), r)
		require.NoError(t, err)
	}
	mine, err := uc.ListConsents(context.Background(), "cust-1", 0, 10)
	require.NoError(t, err)
	require.Len(t, mine, 1)
	assert.Equal(t, "cust-1", mine[0].CustomerID)
	all, err := uc.ListConsents(context.Background(), "", 0, 10)
	require.NoError(t, err)
	assert.Len(t, all, 2)
	none, err := uc.ListConsents(context.Background(), "cust-3", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, none, "a customer without an account has no consents")
	_, err = uc.ListConsents(context.Background(), "   ", 0, 10)
	assert.NoError(t, err)
}

func TestListConsentsStorageFailures(t *testing.T) {
	for _, method := range []string{"ListAccounts", "ListConsents"} {
		repo, _, uc := setup()
		_, err := paidAccount(repo, uc, "cust-1", "tok-1")
		require.NoError(t, err)
		repo.fail[method] = errBoom
		_, err = uc.ListConsents(context.Background(), "cust-1", 0, 10)
		assert.ErrorIs(t, err, errBoom, method)
	}
}

// What the owner asked for: nothing is charged without the customer's agreement.
func TestCollectBillWithoutConsentChargesNothing(t *testing.T) {
	repo, gw, uc, _ := collectFixture(t)
	repo.consents = map[string]domain.Consent{}

	_, _, err := uc.CollectBill(context.Background(), collectRequest())

	assert.ErrorIs(t, err, domain.ErrNoConsent)
	assert.Zero(t, gw.calls)
	assert.Len(t, repo.payments, 1, "only the checkout payment exists")
}

func TestCollectBillIssuedBeforeTheConsentIsNeverCharged(t *testing.T) {
	_, gw, uc, _ := collectFixture(t)
	early := collectRequest()
	early.BillIssuedAt = t0.Add(-time.Hour)

	_, _, err := uc.CollectBill(context.Background(), early)

	assert.ErrorIs(t, err, domain.ErrConsentAfterBill)
	assert.Zero(t, gw.calls)
}

func TestCollectBillAfterAWithdrawalChargesNothing(t *testing.T) {
	_, gw, uc, _ := collectFixture(t)
	list, err := uc.ListConsents(context.Background(), "cust-1", 0, 10)
	require.NoError(t, err)
	_, _, err = uc.WithdrawConsent(context.Background(), list[0].ID)
	require.NoError(t, err)

	_, _, err = uc.CollectBill(context.Background(), collectRequest())

	assert.ErrorIs(t, err, domain.ErrConsentWithdrawn, "a bill already issued is not charged after the withdrawal")
	assert.Zero(t, gw.calls)
}

func TestCollectBillAConsentForAnotherMethodIsNoConsentForTheMethodOnFile(t *testing.T) {
	repo, gw, uc, acc := collectFixture(t)
	repo.payments["later"] = domain.Payment{ID: "later", AccountID: acc.ID, Status: domain.PaymentDone, PaymentMethodID: "tok-2", PaymentDate: t0.Add(time.Minute)}

	_, _, err := uc.CollectBill(context.Background(), collectRequest())

	assert.ErrorIs(t, err, domain.ErrNoConsent, "the customer agreed to tok-1, the method on file is tok-2")
	assert.Zero(t, gw.calls)
}

// A charge that was made stays the answer after a withdrawal: a replay is not a new charge.
func TestCollectBillReplayAnswersAfterTheConsentWasWithdrawn(t *testing.T) {
	_, gw, uc, _ := collectFixture(t)
	first, _, err := uc.CollectBill(context.Background(), collectRequest())
	require.NoError(t, err)
	list, err := uc.ListConsents(context.Background(), "cust-1", 0, 10)
	require.NoError(t, err)
	_, _, err = uc.WithdrawConsent(context.Background(), list[0].ID)
	require.NoError(t, err)

	again, replayed, err := uc.CollectBill(context.Background(), collectRequest())

	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first.ID, again.ID)
	assert.Equal(t, 1, gw.calls)
}

// The two clocks (Billing's bill date, this service's consent time) may differ by seconds: a bill
// issued within the margin after the consent is not covered, so skew never charges a bill on a
// consent that postdates it.
func TestCollectBillIssuedWithinTheClockSkewOfTheConsentIsNotCharged(t *testing.T) {
	_, gw, uc, _ := collectFixture(t)
	near := collectRequest()
	near.BillIssuedAt = t0.Add(domain.ConsentClockSkew - time.Second)

	_, _, err := uc.CollectBill(context.Background(), near)

	assert.ErrorIs(t, err, domain.ErrConsentAfterBill)
	assert.Zero(t, gw.calls)

	clear := collectRequest()
	clear.BillIssuedAt = t0.Add(domain.ConsentClockSkew)
	_, _, err = uc.CollectBill(context.Background(), clear)
	assert.NoError(t, err)
}
