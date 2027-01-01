package usecase_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/usecase"
)

// fakeAccounts answers the account of each customer; err fails every lookup.
type fakeAccounts struct {
	byCustomer map[string]string
	err        error
	asked      []string
}

func (f *fakeAccounts) AccountOf(_ context.Context, customerID string) (string, error) {
	f.asked = append(f.asked, customerID)
	if f.err != nil {
		return "", f.err
	}
	if id, ok := f.byCustomer[customerID]; ok {
		return id, nil
	}
	return "", domain.ErrNoAccount
}

func withAccounts(a *fakeAccounts) (*usecase.Service, *fakeRepo, *fakePub, *fakePricer) {
	repo := &fakeRepo{}
	pub := &fakePub{repo: repo}
	pricer := &fakePricer{answer: domain.UsagePriceAnswer{Currency: "EUR", NetAmount: n("10"), TaxAmount: n("2"), TaxRate: n("0.2")}}
	return usecase.New(repo, &fakeTM{repo: repo}, pricer, pub, usecase.WithAccounts(a)), repo, pub, pricer
}

func TestRateOrder_AnnouncesTheChargeOnTheCustomersAccount(t *testing.T) {
	acc := &fakeAccounts{byCustomer: map[string]string{"cust-1": "acc-1"}}
	svc, _, pub, _ := withAccounts(acc)
	require.NoError(t, svc.RateOrder(context.Background(), order("cust-1", items)))
	require.Len(t, pub.charges, 2)
	for _, c := range pub.charges {
		assert.Equal(t, "acc-1", c.AccountID)
		assert.Equal(t, "cust-1", c.CustomerID, "the customer stays for the ownership check")
	}
	assert.Equal(t, []string{"cust-1"}, acc.asked, "one lookup for the order")
}

// A customer without an account, or an Account Payment that cannot answer, fails the order before
// anything is stored, so the event is redelivered once the account exists.
func TestRateOrder_NeedsTheAccount(t *testing.T) {
	for name, want := range map[string]error{"none": domain.ErrNoAccount, "down": domain.ErrAccountUnavailable} {
		acc := &fakeAccounts{byCustomer: map[string]string{}}
		if name == "down" {
			acc.err = want
		}
		svc, repo, pub, _ := withAccounts(acc)
		assert.ErrorIs(t, svc.RateOrder(context.Background(), order("cust-1", items)), want, name)
		assert.Empty(t, repo.created, name)
		assert.Empty(t, pub.charges, name)
	}
}

func TestReads_NameTheAccount(t *testing.T) {
	ctx := context.Background()
	acc := &fakeAccounts{byCustomer: map[string]string{"cust-1": "acc-1"}}
	svc, repo, _, _ := withAccounts(acc)
	repo.charge = domain.Charge{ID: "11111111-1111-4111-8111-111111111111", CustomerID: "cust-1"}

	c, err := svc.GetCharge(ctx, repo.charge.ID)
	require.NoError(t, err)
	assert.Equal(t, "acc-1", c.AccountID)

	items, _, err := svc.ListCharges(ctx, "cust-1", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, "acc-1", items[0].AccountID)
}

// A stored charge of a customer with no account keeps the customer id as its reference; an account
// lookup that fails fails the read; a charge that is not found asks nothing.
func TestReads_AccountEdgeCases(t *testing.T) {
	ctx := context.Background()
	id := "11111111-1111-4111-8111-111111111111"
	acc := &fakeAccounts{byCustomer: map[string]string{}}
	svc, repo, _, _ := withAccounts(acc)
	repo.charge = domain.Charge{ID: id, CustomerID: "cust-1"}
	c, err := svc.GetCharge(ctx, id)
	require.NoError(t, err)
	assert.Empty(t, c.AccountID)
	items, _, err := svc.ListCharges(ctx, "cust-1", 0, 10)
	require.NoError(t, err)
	assert.Empty(t, items[0].AccountID)

	acc.err = domain.ErrAccountUnavailable
	_, err = svc.GetCharge(ctx, id)
	assert.ErrorIs(t, err, domain.ErrAccountUnavailable)
	_, _, err = svc.ListCharges(ctx, "cust-1", 0, 10)
	assert.ErrorIs(t, err, domain.ErrAccountUnavailable)

	acc.asked = nil
	repo.getErr = domain.ErrNotFound
	_, err = svc.GetCharge(ctx, id)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	repo.getErr, repo.listErr = nil, errors.New("db")
	_, _, err = svc.ListCharges(ctx, "cust-1", 0, 10)
	assert.Error(t, err)
	assert.Empty(t, acc.asked)
}

func TestRateUsage_NamesTheAccount(t *testing.T) {
	ctx := context.Background()
	acc := &fakeAccounts{byCustomer: map[string]string{"cust-1": "acc-1"}}
	svc, _, pub, _ := withAccounts(acc)
	u := usage()
	u.CustomerID = "cust-1"
	res, err := svc.RateUsage(ctx, u)
	require.NoError(t, err)
	assert.Equal(t, "acc-1", res.Charge.AccountID)
	require.Len(t, pub.charges, 1)
	assert.Equal(t, "acc-1", pub.charges[0].AccountID)

	again, err := svc.RateUsage(ctx, u)
	require.NoError(t, err)
	assert.Equal(t, "acc-1", again.Charge.AccountID, "the stored charge is read on the account too")
}

func TestRateUsage_AccountFailures(t *testing.T) {
	ctx := context.Background()
	u := usage()
	u.CustomerID = "cust-1"
	for name, want := range map[string]error{"none": domain.ErrNoAccount, "down": domain.ErrAccountUnavailable} {
		acc := &fakeAccounts{byCustomer: map[string]string{}}
		if name == "down" {
			acc.err = want
		}
		svc, repo, pub, _ := withAccounts(acc)
		_, err := svc.RateUsage(ctx, u)
		assert.ErrorIs(t, err, want, name)
		assert.Empty(t, repo.usageCreate, name)
		assert.Empty(t, pub.charges, name)
	}

	// A stored charge whose account cannot be read fails the answer.
	acc := &fakeAccounts{byCustomer: map[string]string{"cust-1": "acc-1"}}
	svc, _, _, _ := withAccounts(acc)
	_, err := svc.RateUsage(ctx, u)
	require.NoError(t, err)
	acc.err = domain.ErrAccountUnavailable
	_, err = svc.RateUsage(ctx, u)
	assert.ErrorIs(t, err, domain.ErrAccountUnavailable)
}

// Free usage is never announced, so it does not need an account.
func TestRateUsage_FreeUsageAsksNoAccount(t *testing.T) {
	acc := &fakeAccounts{byCustomer: map[string]string{}}
	svc, _, _, pricer := withAccounts(acc)
	pricer.answer = domain.UsagePriceAnswer{Currency: "EUR", NetAmount: n("0"), TaxAmount: n("0"), TaxRate: n("0")}
	u := usage()
	u.CustomerID = "cust-1"
	res, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.True(t, res.Free)
	assert.Empty(t, acc.asked)
}
