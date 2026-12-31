package usecase_test

import (
	"context"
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

func (f *fakeRepo) CreateCharges(_ context.Context, cs []domain.Charge) (int64, error) {
	f.created = append(f.created, cs)
	if f.inTx != nil {
		*f.inTx = f.txFlag
	}
	return int64(len(cs)), f.insertErr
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
	repo := &fakeRepo{}
	tm := &fakeTM{repo: repo}
	return usecase.New(repo, tm, nil), repo, tm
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
