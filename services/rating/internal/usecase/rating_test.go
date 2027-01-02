package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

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
	// stored are the order's charges OrderCharges returns; reverseErr and ordersErr fail the calls.
	stored     []domain.Charge
	reversed   [][]domain.Charge
	reverseAt  []time.Time
	reverseErr error
	ordersErr  error
	// alreadyReversed makes ReverseOrderCharges return nothing (the charges were reversed before).
	alreadyReversed bool
	// skip names the charge types the fake treats as stored already (ON CONFLICT DO NOTHING).
	skip map[string]bool
	// rated / ratedErr answer OrderRated.
	rated    bool
	ratedErr error
}

func (f *fakeRepo) OrderRated(context.Context, string) (bool, error) { return f.rated, f.ratedErr }

// fakeOrders is Order Management: it answers the order it holds, or err, and records what was asked.
type fakeOrders struct {
	order domain.OrderEvent
	err   error
	asked []string
}

func (f *fakeOrders) CompletedOrder(_ context.Context, id string) (domain.OrderEvent, error) {
	f.asked = append(f.asked, id)
	return f.order, f.err
}

// fakePub records the announced charges; err fails every publish.
type fakePub struct {
	reversed   []domain.Charge
	reversedTx []bool
	charges    []domain.Charge
	inTx       []bool
	repo       *fakeRepo
	err        error
}

func (f *fakePub) PublishChargeCreated(_ context.Context, c domain.Charge) error {
	f.charges = append(f.charges, c)
	f.inTx = append(f.inTx, f.repo != nil && f.repo.txFlag)
	return f.err
}

func (f *fakePub) PublishChargeReversed(_ context.Context, c domain.Charge) error {
	f.reversed = append(f.reversed, c)
	f.reversedTx = append(f.reversedTx, f.repo != nil && f.repo.txFlag)
	return f.err
}

func (f *fakeRepo) OrderCharges(context.Context, string) ([]domain.Charge, error) {
	return f.stored, f.ordersErr
}

func (f *fakeRepo) ReverseOrderCharges(_ context.Context, _ string, at time.Time) ([]domain.Charge, error) {
	f.reverseAt = append(f.reverseAt, at)
	if f.reverseErr != nil {
		return nil, f.reverseErr
	}
	if f.alreadyReversed {
		return nil, nil
	}
	out := make([]domain.Charge, len(f.stored))
	for i, c := range f.stored {
		c.ReversedAt = at
		out[i] = c
	}
	f.reversed = append(f.reversed, out)
	return out, nil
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

// setupHand is the service wired to Order Management holding the order.
func setupHand(stored domain.OrderEvent, opts ...usecase.Option) (*usecase.Service, *fakeRepo, *fakePub, *fakeOrders) {
	repo := &fakeRepo{}
	pub := &fakePub{repo: repo}
	om := &fakeOrders{order: stored}
	return usecase.New(repo, &fakeTM{repo: repo}, nil, pub, append([]usecase.Option{usecase.WithOrders(om)}, opts...)...), repo, pub, om
}

func TestRateOrderWithTaxRates_RatesTheStoredOrderAndAnnouncesItLikeTheConsumer(t *testing.T) {
	stored := order("cust-1", unrated)
	svc, repo, pub, om := setupHand(stored)

	got, err := svc.RateOrderWithTaxRates(context.Background(), stored.OrderID, rates)

	require.NoError(t, err)
	assert.Equal(t, []string{stored.OrderID}, om.asked)
	require.Len(t, got, 1)
	assert.EqualValues(t, 2400, got[0].Gross, "20.00 + 20%, the stored price")
	assert.Equal(t, "cust-1", got[0].CustomerID, "the stored order's customer")
	assert.Equal(t, "0.2000", got[0].TaxRate)
	assert.Equal(t, repo.created[0], pub.charges, "announced like a consumed order")
	assert.Equal(t, []bool{true}, pub.inTx)
}

func TestRateOrderWithTaxRates_ARaceWithTheConsumerInsertsNothingTwice(t *testing.T) {
	stored := order("cust-1", unrated)
	svc, repo, pub, _ := setupHand(stored)
	repo.skip = map[string]bool{domain.TypeRecurring: true}

	got, err := svc.RateOrderWithTaxRates(context.Background(), stored.OrderID, rates)

	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Empty(t, pub.charges)
}

func TestRateOrderWithTaxRates_NamesTheAccountOnTheCharges(t *testing.T) {
	stored := order("cust-1", unrated)
	svc, repo, pub, _ := setupHand(stored, usecase.WithAccounts(&fakeAccounts{byCustomer: map[string]string{"cust-1": "acc-1"}}))

	got, err := svc.RateOrderWithTaxRates(context.Background(), stored.OrderID, rates)

	require.NoError(t, err)
	assert.Equal(t, "acc-1", got[0].AccountID)
	assert.Equal(t, "acc-1", pub.charges[0].AccountID)
	assert.Empty(t, repo.created[0][0].AccountID, "the repository's slice is not changed")
}

func TestRateOrderWithTaxRates_IsOffWithoutOrderManagement(t *testing.T) {
	svc, repo, _ := setup()
	_, err := svc.RateOrderWithTaxRates(context.Background(), order("c", unrated).OrderID, rates)
	assert.ErrorIs(t, err, domain.ErrOrdersDisabled)
	assert.Empty(t, repo.created)
}

func TestRateOrderWithTaxRates_Refuses(t *testing.T) {
	ctx := context.Background()
	stored := order("cust-1", unrated)
	id := stored.OrderID

	for name, tc := range map[string]struct {
		id     string
		stored domain.OrderEvent
		setup  func(*fakeRepo, *fakeOrders)
		rates  map[string]json.Number
		want   error
	}{
		"an orderId that is no UUID":  {"nope", stored, nil, rates, domain.ErrInvalidRating},
		"an order rated already":      {id, stored, func(r *fakeRepo, _ *fakeOrders) { r.rated = true }, rates, domain.ErrOrderRated},
		"an unknown order":            {id, stored, func(_ *fakeRepo, o *fakeOrders) { o.err = domain.ErrNotFound }, rates, domain.ErrNotFound},
		"an order not completed":      {id, stored, func(_ *fakeRepo, o *fakeOrders) { o.err = domain.ErrOrderNotCompleted }, rates, domain.ErrOrderNotCompleted},
		"order management down":       {id, stored, func(_ *fakeRepo, o *fakeOrders) { o.err = domain.ErrOrdersUnavailable }, rates, domain.ErrOrdersUnavailable},
		"a stored order w/o customer": {id, order("", unrated), nil, rates, domain.ErrInvalidRating},
		"rates that fit no item":      {id, stored, nil, map[string]json.Number{"zz": "0.2"}, domain.ErrInvalidRating},
		"an order unratable still": {id, order("c", `[{"id":"i1","itemPrice":[{"priceType":"recurring","unitPrice":-1}]}]`), nil,
			rates, domain.ErrInvalidEvent},
	} {
		svc, repo, _, om := setupHand(tc.stored)
		if tc.setup != nil {
			tc.setup(repo, om)
		}
		_, err := svc.RateOrderWithTaxRates(ctx, tc.id, tc.rates)
		assert.ErrorIs(t, err, tc.want, name)
		assert.Empty(t, repo.created, name)
	}
}

func TestRateOrderWithTaxRates_FailuresOfTheStoreAndOfAccountsPassThrough(t *testing.T) {
	stored := order("c", unrated)
	svc, repo, _, _ := setupHand(stored)
	repo.insertErr = errors.New("db down")
	_, err := svc.RateOrderWithTaxRates(context.Background(), stored.OrderID, rates)
	assert.ErrorIs(t, err, repo.insertErr)

	svc, repo, _, _ = setupHand(stored)
	repo.ratedErr = errors.New("count failed")
	_, err = svc.RateOrderWithTaxRates(context.Background(), stored.OrderID, rates)
	assert.ErrorIs(t, err, repo.ratedErr)

	svc, _, _, _ = setupHand(stored, usecase.WithAccounts(&fakeAccounts{err: domain.ErrAccountUnavailable}))
	_, err = svc.RateOrderWithTaxRates(context.Background(), stored.OrderID, rates)
	assert.ErrorIs(t, err, domain.ErrAccountUnavailable)
}

func twoStored() []domain.Charge {
	return []domain.Charge{
		{ID: "c1", CustomerID: "cust-1", OrderID: "o", ItemKey: "i1", Type: domain.TypeRecurring, Gross: 2400},
		{ID: "c2", CustomerID: "cust-1", OrderID: "o", ItemKey: "i1", Type: domain.TypeOneTime, Gross: 1200},
	}
}

func cancelled(result string) domain.OrderCancelled {
	return domain.OrderCancelled{OrderID: uuid.NewString(), Result: result}
}

// Every charge of a cancelled order is reversed and announced, in the transaction of the reversal.
func TestReverseOrder_ReversesAndAnnouncesEveryChargeInTheTransaction(t *testing.T) {
	for _, result := range []string{domain.CancelResultCancelled, domain.CancelResultAlreadyCancelled} {
		svc, repo, tm, pub := setupPub()
		repo.stored = twoStored()

		require.NoError(t, svc.ReverseOrder(context.Background(), cancelled(result)), result)

		require.Len(t, pub.reversed, 2, result)
		assert.Equal(t, []string{"c1", "c2"}, []string{pub.reversed[0].ID, pub.reversed[1].ID})
		assert.Equal(t, []bool{true, true}, pub.reversedTx, "announced on the transaction of the reversal")
		assert.Equal(t, 1, tm.runs)
		assert.False(t, pub.reversed[0].ReversedAt.IsZero(), "the announcement says when")
		assert.Empty(t, pub.charges, "nothing is announced as created")
	}
}

// A redelivered cancel reverses nothing, so it announces nothing.
func TestReverseOrder_ARedeliveryAnnouncesNothing(t *testing.T) {
	svc, repo, _, pub := setupPub()
	repo.stored = twoStored()
	repo.alreadyReversed = true
	require.NoError(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)))
	assert.Empty(t, pub.reversed)
	assert.Len(t, repo.reverseAt, 1, "the reversal was tried (the key makes it a no-op)")
}

// A not_found (or unknown) result, and an order with no charges, change nothing.
func TestReverseOrder_NoOps(t *testing.T) {
	svc, repo, tm, pub := setupPub()
	repo.stored = twoStored()
	for _, result := range []string{"not_found", "", "other"} {
		require.NoError(t, svc.ReverseOrder(context.Background(), cancelled(result)), result)
	}
	svc2, repo2, tm2, pub2 := setupPub()
	require.NoError(t, svc2.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)), "no charges")

	assert.Zero(t, tm.runs+tm2.runs)
	assert.Empty(t, repo.reverseAt)
	assert.Empty(t, repo2.reverseAt)
	assert.Empty(t, pub.reversed)
	assert.Empty(t, pub2.reversed)
}

func TestReverseOrder_Failures(t *testing.T) {
	boom := errors.New("db down")

	svc, _, _, _ := setupPub()
	err := svc.ReverseOrder(context.Background(), domain.OrderCancelled{OrderID: "x", Result: domain.CancelResultCancelled})
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "an orderId that is no UUID is dead-lettered")

	svc, repo, _, _ := setupPub()
	repo.ordersErr = boom
	assert.ErrorIs(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)), boom)

	svc, repo, _, _ = setupPub()
	repo.stored = twoStored()
	repo.reverseErr = boom
	assert.ErrorIs(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)), boom)

	svc, repo, _, pub := setupPub()
	repo.stored = twoStored()
	pub.err = boom
	assert.ErrorIs(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)), boom, "an announcement failure fails the unit")

	svc, repo, tm, _ := setupPub()
	repo.stored = twoStored()
	tm.err = boom
	assert.ErrorIs(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)), boom)
}

// The announcement names the customer's TMF666 account; a customer without one is still reversed
// (the account only names the charge), and an Account Payment that cannot answer retries the event.
func TestReverseOrder_NamesTheAccountButDoesNotNeedIt(t *testing.T) {
	acc := &fakeAccounts{byCustomer: map[string]string{"cust-1": "acc-1"}}
	svc, repo, pub, _ := withAccounts(acc)
	repo.stored = twoStored()
	require.NoError(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)))
	require.Len(t, pub.reversed, 2)
	assert.Equal(t, "acc-1", pub.reversed[0].AccountID)

	none := &fakeAccounts{byCustomer: map[string]string{}}
	svc, repo, pub, _ = withAccounts(none)
	repo.stored = twoStored()
	require.NoError(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)))
	require.Len(t, pub.reversed, 2)
	assert.Empty(t, pub.reversed[0].AccountID)

	down := &fakeAccounts{err: domain.ErrAccountUnavailable}
	svc, repo, pub, _ = withAccounts(down)
	repo.stored = twoStored()
	assert.ErrorIs(t, svc.ReverseOrder(context.Background(), cancelled(domain.CancelResultCancelled)), domain.ErrAccountUnavailable)
	assert.Empty(t, pub.reversed)
	assert.Empty(t, repo.reverseAt, "nothing was reversed while the account could not be read")
}
