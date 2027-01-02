package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/usecase"
)

type fakeRepo struct {
	created   [][]domain.Charge
	insertErr error
	inTx      *bool
	txFlag    bool
	charge    domain.Charge
	getErr    error
	listed    string
	listErr   error

	usage       map[string]domain.Charge
	usageCreate []domain.Charge
	usageGetErr error
	usageErr    error
	// racer, when set, stores the usage charge just before CreateUsageCharge looks (a second replica).
	racer *domain.Charge
	// skip names the charge types the fake treats as stored already (ON CONFLICT DO NOTHING).
	skip map[string]bool
}

// fakePub records the announced charges; err fails every publish.
type fakePub struct {
	charges []domain.Charge
	inTx    []bool
	repo    *fakeRepo
	err     error
}

func (f *fakePub) PublishChargeCreated(_ context.Context, c domain.Charge) error {
	f.charges = append(f.charges, c)
	f.inTx = append(f.inTx, f.repo != nil && f.repo.txFlag)
	return f.err
}

func (f *fakeRepo) CreateUsageCharge(_ context.Context, c domain.Charge) (bool, error) {
	f.usageCreate = append(f.usageCreate, c)
	if f.usageErr != nil {
		return false, f.usageErr
	}
	if f.racer != nil {
		f.usage = map[string]domain.Charge{c.UsageID: *f.racer}
		return false, nil
	}
	f.usage = map[string]domain.Charge{c.UsageID: c}
	return true, nil
}
func (f *fakeRepo) GetUsageCharge(_ context.Context, id string) (domain.Charge, error) {
	if f.usageGetErr != nil {
		return domain.Charge{}, f.usageGetErr
	}
	if c, ok := f.usage[id]; ok {
		return c, nil
	}
	return domain.Charge{}, domain.ErrNotFound
}

func (f *fakeRepo) CreateCharges(_ context.Context, cs []domain.Charge) ([]domain.Charge, error) {
	f.created = append(f.created, cs)
	if f.inTx != nil {
		*f.inTx = f.txFlag
	}
	if f.insertErr != nil {
		return nil, f.insertErr
	}
	if f.skip != nil {
		var out []domain.Charge
		for _, c := range cs {
			if !f.skip[c.Type] {
				out = append(out, c)
			}
		}
		return out, nil
	}
	return cs, nil
}
func (f *fakeRepo) GetCharge(context.Context, string) (domain.Charge, error) {
	return f.charge, f.getErr
}
func (f *fakeRepo) ListCharges(_ context.Context, customer string, _, _ int) ([]domain.Charge, int64, error) {
	f.listed = customer
	return []domain.Charge{f.charge}, 1, f.listErr
}

type fakeTM struct {
	repo *fakeRepo
	err  error
	runs int
}

func (f *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	f.runs++
	if f.err != nil {
		return f.err
	}
	f.repo.txFlag = true
	defer func() { f.repo.txFlag = false }()
	return fn(ctx)
}

const items = `[{"id":"i1","offeringId":"o","quantity":2,"itemPrice":[
	{"priceType":"recurring","unitPrice":10,"currency":"EUR","taxRate":0.2},
	{"priceType":"oneTime","unitPrice":5,"currency":"EUR","taxRate":0.2,"netAmount":10,"taxAmount":2}]}]`

func setup() (*usecase.Service, *fakeRepo, *fakeTM) {
	svc, repo, tm, _ := setupPub()
	return svc, repo, tm
}

func setupPub() (*usecase.Service, *fakeRepo, *fakeTM, *fakePub) {
	repo := &fakeRepo{}
	tm := &fakeTM{repo: repo}
	pub := &fakePub{repo: repo}
	return usecase.New(repo, tm, nil, pub), repo, tm, pub
}

// One event per inserted charge, in the transaction of the insert.
func TestRateOrder_AnnouncesEachInsertedChargeInTheTransaction(t *testing.T) {
	svc, repo, _, pub := setupPub()
	require.NoError(t, svc.RateOrder(context.Background(), order("cust-1", items)))

	require.Len(t, pub.charges, 2)
	assert.Equal(t, repo.created[0], pub.charges)
	assert.Equal(t, []bool{true, true}, pub.inTx, "announced on the transaction of the insert")
}

// A redelivery inserts nothing, so it announces nothing; a partly stored order announces only the rest.
func TestRateOrder_AnnouncesNothingForAStoredCharge(t *testing.T) {
	svc, repo, _, pub := setupPub()
	repo.skip = map[string]bool{domain.TypeRecurring: true, domain.TypeOneTime: true}
	require.NoError(t, svc.RateOrder(context.Background(), order("cust-1", items)))
	assert.Empty(t, pub.charges, "a redelivery announces nothing")

	repo.skip = map[string]bool{domain.TypeRecurring: true}
	require.NoError(t, svc.RateOrder(context.Background(), order("cust-1", items)))
	require.Len(t, pub.charges, 1)
	assert.Equal(t, domain.TypeOneTime, pub.charges[0].Type, "only the charge that was inserted")
}

func TestRateOrder_AnAnnouncementFailureFailsTheOrder(t *testing.T) {
	svc, _, _, pub := setupPub()
	pub.err = errors.New("outbox down")
	assert.ErrorIs(t, svc.RateOrder(context.Background(), order("cust-1", items)), pub.err)
}

func order(customer, itemsJSON string) domain.OrderEvent {
	return domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: customer, Items: []byte(itemsJSON)}
}

func TestRateOrder_StoresTheChargesInOneTransaction(t *testing.T) {
	svc, repo, tm := setup()
	var inTx bool
	repo.inTx = &inTx
	e := order("cust-1", items)

	require.NoError(t, svc.RateOrder(context.Background(), e))

	require.Len(t, repo.created, 1)
	require.Len(t, repo.created[0], 2, "the recurring line and the fee are separate lines")
	assert.Equal(t, "recurring", repo.created[0][0].Type)
	assert.EqualValues(t, 2400, repo.created[0][0].Gross)
	assert.Equal(t, "oneTime", repo.created[0][1].Type)
	assert.EqualValues(t, 1200, repo.created[0][1].Gross)
	assert.Equal(t, "cust-1", repo.created[0][0].CustomerID)
	assert.Equal(t, 1, tm.runs)
	assert.True(t, inTx, "the write runs inside the transaction")
}

func TestRateOrder_Skips(t *testing.T) {
	var logs strings.Builder
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(orig) })
	for name, e := range map[string]domain.OrderEvent{
		"no customer":     order("", items),
		"nothing to rate": order("c", `[{"id":"i"}]`),
		"no items":        order("c", ``),
	} {
		svc, repo, tm := setup()
		require.NoError(t, svc.RateOrder(context.Background(), e), name)
		assert.Empty(t, repo.created, name)
		assert.Zero(t, tm.runs, name)
	}
	assert.Contains(t, logs.String(), "without a customerId")
	assert.Contains(t, logs.String(), "nothing to charge")
}

func TestRateOrder_Failures(t *testing.T) {
	svc, repo, _ := setup()
	err := svc.RateOrder(context.Background(), domain.OrderEvent{OrderID: "x", CustomerID: "c"})
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "an orderId that is no UUID")
	err = svc.RateOrder(context.Background(), order("c", `[{"id":"i","quantity":0}]`))
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "an item that cannot be rated")
	assert.Empty(t, repo.created)

	boom := errors.New("db down")
	repo.insertErr = boom
	assert.ErrorIs(t, svc.RateOrder(context.Background(), order("c", items)), boom, "retried, not dead-lettered")

	svc, repo, tm := setup()
	tm.err = boom
	assert.ErrorIs(t, svc.RateOrder(context.Background(), order("c", items)), boom)
	assert.Empty(t, repo.created)
}

func TestGetCharge(t *testing.T) {
	svc, repo, _ := setup()
	repo.charge = domain.Charge{ID: "x", Gross: 5}
	_, err := svc.GetCharge(context.Background(), "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound, "no query for an id that cannot exist")

	got, err := svc.GetCharge(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, repo.charge, got)

	repo.getErr = domain.ErrNotFound
	_, err = svc.GetCharge(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestListCharges(t *testing.T) {
	svc, repo, _ := setup()
	_, _, err := svc.ListCharges(context.Background(), "", 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	_, _, err = svc.ListCharges(context.Background(), strings.Repeat("c", 129), 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	got, total, err := svc.ListCharges(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.EqualValues(t, 1, total)
	assert.Equal(t, "c1", repo.listed)
}

const unrated = `[{"id":"i1","offeringId":"o","quantity":2,"itemPrice":[
	{"priceType":"recurring","unitPrice":10,"currency":"EUR"}]}]`

var rates = map[string]json.Number{"i1": "0.2"}

func TestRateOrderWithTaxRates_RatesAndAnnouncesTheOrderLikeTheConsumer(t *testing.T) {
	svc, repo, tm, pub := setupPub()
	e := order("cust-1", unrated)

	got, err := svc.RateOrderWithTaxRates(context.Background(), e, rates)

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.EqualValues(t, 2400, got[0].Gross, "20.00 + 20%")
	assert.Equal(t, "0.2000", got[0].TaxRate)
	assert.Equal(t, 1, tm.runs)
	assert.Equal(t, repo.created[0], pub.charges, "announced like a consumed order")
	assert.Equal(t, []bool{true}, pub.inTx)
}

func TestRateOrderWithTaxRates_ARepeatInsertsNothing(t *testing.T) {
	svc, repo, _, pub := setupPub()
	repo.skip = map[string]bool{domain.TypeRecurring: true}

	got, err := svc.RateOrderWithTaxRates(context.Background(), order("cust-1", unrated), rates)

	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, pub.charges)
}

func TestRateOrderWithTaxRates_NamesTheAccountOnTheCharges(t *testing.T) {
	repo := &fakeRepo{}
	pub := &fakePub{repo: repo}
	svc := usecase.New(repo, &fakeTM{repo: repo}, nil, pub, usecase.WithAccounts(&fakeAccounts{byCustomer: map[string]string{"cust-1": "acc-1"}}))

	got, err := svc.RateOrderWithTaxRates(context.Background(), order("cust-1", unrated), rates)

	require.NoError(t, err)
	assert.Equal(t, "acc-1", got[0].AccountID)
	assert.Equal(t, "acc-1", pub.charges[0].AccountID)
	assert.Empty(t, repo.created[0][0].AccountID, "the repository's slice is not changed")
}

func TestRateOrderWithTaxRates_Refuses(t *testing.T) {
	svc, repo, _ := setup()
	ctx := context.Background()

	_, err := svc.RateOrderWithTaxRates(ctx, domain.OrderEvent{OrderID: "nope", CustomerID: "c", Items: []byte(unrated)}, rates)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "an orderId that is no UUID")

	_, err = svc.RateOrderWithTaxRates(ctx, order("", unrated), rates)
	assert.ErrorIs(t, err, domain.ErrInvalidRating, "an order without a customer is refused, not skipped")

	_, err = svc.RateOrderWithTaxRates(ctx, order("c", unrated), map[string]json.Number{"zz": "0.2"})
	assert.ErrorIs(t, err, domain.ErrInvalidRating, "rates that fit no item")

	_, err = svc.RateOrderWithTaxRates(ctx, order("c", `[{"id":"i1","itemPrice":[{"priceType":"recurring","unitPrice":-1}]}]`), rates)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "an order that cannot be rated even with a rate")
	assert.Empty(t, repo.created)
}

func TestRateOrderWithTaxRates_FailuresOfTheStoreAndOfAccountsPassThrough(t *testing.T) {
	svc, repo, _ := setup()
	repo.insertErr = errors.New("db down")
	_, err := svc.RateOrderWithTaxRates(context.Background(), order("c", unrated), rates)
	assert.ErrorIs(t, err, repo.insertErr)

	repo2 := &fakeRepo{}
	svc = usecase.New(repo2, &fakeTM{repo: repo2}, nil, &fakePub{}, usecase.WithAccounts(&fakeAccounts{err: domain.ErrAccountUnavailable}))
	_, err = svc.RateOrderWithTaxRates(context.Background(), order("c", unrated), rates)
	assert.ErrorIs(t, err, domain.ErrAccountUnavailable)
}
