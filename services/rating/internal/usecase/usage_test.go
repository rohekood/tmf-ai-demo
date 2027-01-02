package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/usecase"
)

type fakePricer struct {
	answer  domain.UsagePriceAnswer
	err     error
	queries []domain.UsagePriceQuery
}

func (f *fakePricer) PriceUsage(_ context.Context, q domain.UsagePriceQuery) (domain.UsagePriceAnswer, error) {
	f.queries = append(f.queries, q)
	return f.answer, f.err
}

func n(s string) *json.Number { v := json.Number(s); return &v }

func usageSetup() (*usecase.Service, *fakeRepo, *fakeTM, *fakePricer) {
	svc, repo, tm, pricer, _ := usageSetupPub()
	return svc, repo, tm, pricer
}

func usageSetupPub() (*usecase.Service, *fakeRepo, *fakeTM, *fakePricer, *fakePub) {
	repo := &fakeRepo{}
	tm := &fakeTM{repo: repo}
	pub := &fakePub{repo: repo}
	pricer := &fakePricer{answer: domain.UsagePriceAnswer{Currency: "EUR", NetAmount: n("10"), TaxAmount: n("2"), TaxRate: n("0.2")}}
	return usecase.New(repo, tm, pricer, pub), repo, tm, pricer, pub
}

// One event for the usage charge that was inserted, in the transaction; none for a redelivery,
// for the loser of a race, for free usage, or when the announcement fails (which fails the rating).
func TestRateUsage_AnnouncesTheInsertedChargeOnce(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, pub := usageSetupPub()
	u := usage()
	res, err := svc.RateUsage(ctx, u)
	require.NoError(t, err)
	require.Len(t, pub.charges, 1)
	assert.Equal(t, res.Charge, pub.charges[0])
	assert.Equal(t, []bool{true}, pub.inTx)
	_, err = svc.RateUsage(ctx, u)
	require.NoError(t, err)
	assert.Len(t, pub.charges, 1, "a redelivery announces nothing")

	svc, repo, _, _, pub := usageSetupPub()
	repo.racer = &domain.Charge{UsageID: "x"}
	_, _ = svc.RateUsage(ctx, usage())
	assert.Empty(t, pub.charges, "the loser of a race inserted nothing")

	svc, _, _, pricer, pub := usageSetupPub()
	pricer.answer = domain.UsagePriceAnswer{Currency: "EUR", NetAmount: n("0"), TaxAmount: n("0"), TaxRate: n("0")}
	res, err = svc.RateUsage(ctx, usage())
	require.NoError(t, err)
	assert.True(t, res.Free)
	assert.Empty(t, pub.charges, "free usage is stored but never announced")

	svc, _, _, _, pub = usageSetupPub()
	pub.err = errors.New("outbox down")
	_, err = svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, pub.err)
}

func usage() domain.UsageRecord {
	return domain.UsageRecord{
		ID: uuid.NewString(), CustomerID: "cust-1", OfferingID: "off-1", Type: "data", Quantity: 500,
		Date: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
	}
}

func TestRateUsage_PricesThroughPricingAndStoresOnce(t *testing.T) {
	svc, repo, tm, pricer := usageSetup()
	u := usage()

	res, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.EqualValues(t, 1200, res.Charge.Gross)
	assert.Equal(t, u.ID, res.Charge.UsageID)
	require.Len(t, pricer.queries, 1)
	assert.Equal(t, domain.UsagePriceQuery{CustomerID: "cust-1", OfferingID: "off-1", UsageType: "data", Quantity: 500, Date: u.Date}, pricer.queries[0])
	assert.Equal(t, 1, tm.runs, "the insert runs in a transaction")

	// A redelivery answers the stored charge: Pricing is not asked again and nothing is inserted.
	again, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.False(t, again.Created)
	assert.Equal(t, res.Charge, again.Charge)
	assert.Len(t, pricer.queries, 1)
	assert.Len(t, repo.usageCreate, 1)
}

func TestRateUsage_TheSameIDWithOtherContentIsAConflict(t *testing.T) {
	svc, _, _, _ := usageSetup()
	u := usage()
	_, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)

	u.Quantity++
	_, err = svc.RateUsage(context.Background(), u)
	assert.ErrorIs(t, err, domain.ErrUsageConflict)
}

func TestRateUsage_ARaceOnTheSameIDAnswersTheWinner(t *testing.T) {
	svc, repo, _, _ := usageSetup()
	u := usage()
	winner := domain.Charge{ID: "winner", CustomerID: u.CustomerID, OfferingID: u.OfferingID, UsageID: u.ID, UsageType: u.Type, Quantity: u.Quantity, UsageDate: u.Date}
	repo.racer = &winner

	res, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.False(t, res.Created)
	assert.Equal(t, "winner", res.Charge.ID)
}

func TestRateUsage_FreeUsageIsStoredSoARedeliveryDoesNotAskPricingAgain(t *testing.T) {
	svc, repo, _, pricer := usageSetup()
	pricer.answer = domain.UsagePriceAnswer{Currency: "EUR", NetAmount: n("0"), TaxAmount: n("0")}
	u := usage()

	res, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.True(t, res.Free)
	assert.True(t, res.Created)
	assert.Len(t, repo.usageCreate, 1, "a zero charge is stored")

	again, err := svc.RateUsage(context.Background(), u)
	require.NoError(t, err)
	assert.True(t, again.Free)
	assert.False(t, again.Created)
	assert.Len(t, pricer.queries, 1, "Pricing is not asked again")
	assert.Len(t, repo.usageCreate, 1)

	u.Quantity++
	_, err = svc.RateUsage(context.Background(), u)
	assert.ErrorIs(t, err, domain.ErrUsageConflict, "a reused id with other content is refused, free or not")
}

func TestRateUsage_Failures(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("db down")

	svc := usecase.New(&fakeRepo{}, &fakeTM{}, nil, &fakePub{})
	_, err := svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, domain.ErrUsageDisabled, "no Pricing configured")

	svc, _, _, _ = usageSetup()
	bad := usage()
	bad.Quantity = 0
	_, err = svc.RateUsage(ctx, bad)
	assert.ErrorIs(t, err, domain.ErrInvalidUsage)

	svc, repo, _, pricer := usageSetup()
	repo.usageGetErr = boom
	_, err = svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, boom, "the lookup failed: retried, Pricing not asked")
	assert.Empty(t, pricer.queries)

	svc, _, _, pricer = usageSetup()
	pricer.err = domain.ErrNoUsagePrice
	_, err = svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, domain.ErrNoUsagePrice)

	svc, _, _, pricer = usageSetup()
	pricer.answer = domain.UsagePriceAnswer{}
	_, err = svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, domain.ErrPriceUnavailable, "an answer that cannot be read")

	svc, repo, _, _ = usageSetup()
	repo.usageErr = boom
	_, err = svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, boom)

	svc, repo, _, _ = usageSetup()
	repo.racer = &domain.Charge{}
	_, err = svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, domain.ErrUsageConflict, "the stored winner has other content")
}

func TestRateUsage_ALookupFailureAfterALostRaceIsReturned(t *testing.T) {
	repo := &fakeRepo{racer: &domain.Charge{}}
	boom := errors.New("db down")
	// First lookup: not found. After the lost insert the reload fails.
	failing := &failAfterInsert{fakeRepo: repo, err: boom}
	svc := usecase.New(failing, &fakeTM{repo: repo}, &fakePricer{answer: domain.UsagePriceAnswer{Currency: "EUR", NetAmount: n("1"), TaxAmount: n("0"), TaxRate: n("0")}}, &fakePub{})
	_, err := svc.RateUsage(context.Background(), usage())
	assert.ErrorIs(t, err, boom)
}

// failAfterInsert fails the usage lookup once the insert was attempted.
type failAfterInsert struct {
	*fakeRepo
	err error
}

func (f *failAfterInsert) GetUsageCharge(ctx context.Context, id string) (domain.Charge, error) {
	if len(f.usageCreate) > 0 {
		return domain.Charge{}, f.err
	}
	return f.fakeRepo.GetUsageCharge(ctx, id)
}

// Usage of an erased customer is refused before Pricing is asked or anything is looked up: its
// earlier charges carry a tombstone id now. A failure of the ledger check is retried.
func TestRateUsage_ErasedCustomerIsRefused(t *testing.T) {
	ctx := context.Background()
	svc, repo, tm, pricer := usageSetup()
	repo.erased = true
	repo.usageGetErr = errors.New("must not be looked up")
	_, err := svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, domain.ErrCustomerErased)
	assert.Empty(t, pricer.queries)
	assert.Zero(t, tm.runs, "nothing is stored")

	svc, repo, _, pricer = usageSetup()
	repo.erasedErr = errors.New("ledger down")
	_, err = svc.RateUsage(ctx, usage())
	assert.ErrorIs(t, err, repo.erasedErr)
	assert.Empty(t, pricer.queries)
}
