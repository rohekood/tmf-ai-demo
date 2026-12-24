package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/quote/internal/core/domain"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fakeRepo struct {
	cart                     domain.PricedCart
	cartErr, createErr       error
	getErr, listErr, markErr error
	upserted                 []domain.PricedCart
	created                  []domain.Quote
	quote                    domain.Quote
	// afterMark replaces the stored quote once MarkAccepted ran (a concurrent accept's result).
	marked   []time.Time
	customer string
}

func (f *fakeRepo) UpsertPricedCart(_ context.Context, c domain.PricedCart) error {
	f.upserted = append(f.upserted, c)
	return f.cartErr
}
func (f *fakeRepo) GetPricedCart(context.Context, string) (domain.PricedCart, error) {
	return f.cart, f.cartErr
}
func (f *fakeRepo) CreateQuote(_ context.Context, q domain.Quote) error {
	f.created = append(f.created, q)
	return f.createErr
}
func (f *fakeRepo) GetQuote(context.Context, string) (domain.Quote, error) { return f.quote, f.getErr }
func (f *fakeRepo) ListQuotes(_ context.Context, customer string, _, _ int) ([]domain.Quote, error) {
	f.customer = customer
	return []domain.Quote{f.quote}, f.listErr
}
func (f *fakeRepo) MarkAccepted(_ context.Context, _ string, at time.Time) error {
	f.marked = append(f.marked, at)
	f.quote.State = domain.StateAccepted
	return f.markErr
}

func newUC(repo *fakeRepo) *quoteUseCase {
	uc := NewQuoteUseCase(repo, 24*time.Hour).(*quoteUseCase)
	uc.now = func() time.Time { return t0 }
	return uc
}

func TestCartPriced_StoresTheReplica(t *testing.T) {
	repo := &fakeRepo{}
	require.NoError(t, newUC(repo).CartPriced(context.Background(), domain.PricedCart{CartID: "c"}))
	assert.Equal(t, []domain.PricedCart{{CartID: "c"}}, repo.upserted)
}

func TestCreateQuote_FromAPricedCart(t *testing.T) {
	repo := &fakeRepo{cart: domain.PricedCart{CartID: "c", CustomerID: "u", Items: []domain.Item{{ID: "i"}}}}

	q, err := newUC(repo).CreateQuote(context.Background(), "c")

	require.NoError(t, err)
	_, parseErr := uuid.Parse(q.ID)
	assert.NoError(t, parseErr)
	assert.Equal(t, domain.StateApproved, q.State)
	assert.Equal(t, t0.Add(24*time.Hour), q.ValidUntil)
	assert.Equal(t, []domain.Quote{q}, repo.created)
}

func TestCreateQuote_Failures(t *testing.T) {
	ctx := context.Background()
	_, err := newUC(&fakeRepo{}).CreateQuote(ctx, "  ")
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	_, err = newUC(&fakeRepo{cartErr: domain.ErrCartNotPriced}).CreateQuote(ctx, "c")
	assert.ErrorIs(t, err, domain.ErrCartNotPriced)

	_, err = newUC(&fakeRepo{cart: domain.PricedCart{CartID: "c"}}).CreateQuote(ctx, "c")
	assert.ErrorIs(t, err, domain.ErrCartNotPriced, "a cart without items cannot be quoted")

	boom := errors.New("db down")
	repo := &fakeRepo{cart: domain.PricedCart{CartID: "c", Items: []domain.Item{{}}}, createErr: boom}
	_, err = newUC(repo).CreateQuote(ctx, "c")
	assert.ErrorIs(t, err, boom)
}

func TestGetQuote(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{quote: domain.Quote{ID: id}}
	uc := newUC(repo)

	q, err := uc.GetQuote(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, id, q.ID)

	_, err = uc.GetQuote(context.Background(), "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound, "a non-UUID id never reaches the database")
}

func TestListQuotes(t *testing.T) {
	repo := &fakeRepo{quote: domain.Quote{ID: "a"}}
	got, err := newUC(repo).ListQuotes(context.Background(), "u1", 0, 10)
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, "u1", repo.customer)

	_, err = newUC(&fakeRepo{listErr: errors.New("x")}).ListQuotes(context.Background(), "", 0, 10)
	assert.Error(t, err)
}

func TestNow(t *testing.T) {
	assert.Equal(t, t0, newUC(&fakeRepo{}).Now())
}

func TestAcceptQuote_ApprovedQuoteWithinValidity(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{quote: domain.Quote{ID: id, State: domain.StateApproved, ValidUntil: t0.Add(time.Hour)}}

	q, err := newUC(repo).AcceptQuote(context.Background(), id)

	require.NoError(t, err)
	assert.Equal(t, domain.StateAccepted, q.State)
	assert.Equal(t, []time.Time{t0}, repo.marked)
}

func TestAcceptQuote_IsIdempotentAndSurvivesExpiry(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{quote: domain.Quote{ID: id, State: domain.StateAccepted, ValidUntil: t0.Add(-time.Hour)}}

	q, err := newUC(repo).AcceptQuote(context.Background(), id)

	require.NoError(t, err)
	assert.Equal(t, domain.StateAccepted, q.State)
	assert.Empty(t, repo.marked, "an accepted quote is not written again")
}

func TestAcceptQuote_ExpiredQuoteIsRejected(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{quote: domain.Quote{ID: id, State: domain.StateApproved, ValidUntil: t0}}

	_, err := newUC(repo).AcceptQuote(context.Background(), id)

	assert.ErrorIs(t, err, domain.ErrQuoteExpired)
	assert.Empty(t, repo.marked)
}

func TestAcceptQuote_Failures(t *testing.T) {
	_, err := newUC(&fakeRepo{}).AcceptQuote(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	id := uuid.NewString()
	boom := errors.New("db down")
	repo := &fakeRepo{quote: domain.Quote{ID: id, State: domain.StateApproved, ValidUntil: t0.Add(time.Hour)}, markErr: boom}
	_, err = newUC(repo).AcceptQuote(context.Background(), id)
	assert.ErrorIs(t, err, boom)
}
