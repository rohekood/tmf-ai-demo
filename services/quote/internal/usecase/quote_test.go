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
	"tmf/services/quote/internal/core/ports"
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
	// latest is the cart version the fake reports; versionErr fails the version calls.
	latest     int
	versionErr error
	versions   map[string]int
	events     []domain.OutboxEvent
	// closed records the states MarkClosed was called with; raceState, when set, is the state a
	// concurrent request left the quote in instead.
	closed    []string
	raceState string
}

func (f *fakeRepo) UpsertCartVersion(_ context.Context, cartID string, v int) error {
	if f.versions == nil {
		f.versions = map[string]int{}
	}
	f.versions[cartID] = v
	return f.versionErr
}
func (f *fakeRepo) LatestCartVersion(context.Context, string) (int, error) {
	return f.latest, f.versionErr
}
func (f *fakeRepo) PruneCartReplicas(context.Context, time.Time) (int64, error) { return 0, nil }
func (f *fakeRepo) PruneOutbox(context.Context, time.Time) (int64, error)       { return 0, nil }
func (f *fakeRepo) MarkClosed(_ context.Context, _ string, state string, _ time.Time) error {
	f.closed = append(f.closed, state)
	if f.raceState != "" {
		f.quote.State = f.raceState
	} else {
		f.quote.State = state
	}
	return f.markErr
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
func (f *fakeRepo) MarkAccepted(_ context.Context, _ string, at time.Time, accepted func(domain.Quote) domain.OutboxEvent) error {
	f.marked = append(f.marked, at)
	f.quote.State = domain.StateAccepted
	f.quote.AcceptedAt = &at
	f.events = append(f.events, accepted(f.quote))
	return f.markErr
}

func newUC(repo ports.Repository) *quoteUseCase {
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

	repo = &fakeRepo{cart: domain.PricedCart{CartID: "c", Items: []domain.Item{{}}}, versionErr: boom}
	_, err = newUC(repo).CreateQuote(ctx, "c")
	assert.ErrorIs(t, err, boom, "a failing version lookup fails the request")
}

func TestCartUpdated_RecordsTheVersion(t *testing.T) {
	repo := &fakeRepo{}
	require.NoError(t, newUC(repo).CartUpdated(context.Background(), "c", 7))
	assert.Equal(t, map[string]int{"c": 7}, repo.versions)
}

func TestCreateQuote_RefusedWhileTheCartIsNewerThanItsPrices(t *testing.T) {
	cart := domain.PricedCart{CartID: "c", Version: 2, Items: []domain.Item{{ID: "i"}}}
	repo := &fakeRepo{cart: cart, latest: 3}
	_, err := newUC(repo).CreateQuote(context.Background(), "c")
	assert.ErrorIs(t, err, domain.ErrCartPricingPending)
	assert.Empty(t, repo.created)

	for _, latest := range []int{0, 2} {
		repo = &fakeRepo{cart: cart, latest: latest}
		_, err = newUC(repo).CreateQuote(context.Background(), "c")
		assert.NoError(t, err, "latest version %d is not newer than the priced one", latest)
	}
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
	require.Len(t, repo.events, 1)
	assert.Equal(t, domain.TopicQuoteAccepted, repo.events[0].Topic)
	assert.Contains(t, string(repo.events[0].Payload), id)
	assert.Equal(t, t0, repo.events[0].CreatedAt)
	_, parseErr := uuid.Parse(repo.events[0].ID)
	assert.NoError(t, parseErr)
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

func approvedQuote(id string, validUntil time.Time) domain.Quote {
	return domain.Quote{ID: id, State: domain.StateApproved, ValidUntil: validUntil}
}

func TestAcceptQuote_RejectedOrCancelledQuoteIsAnInvalidTransition(t *testing.T) {
	for _, state := range []string{domain.StateRejected, domain.StateCancelled} {
		id := uuid.NewString()
		repo := &fakeRepo{quote: domain.Quote{ID: id, State: state, ValidUntil: t0.Add(time.Hour)}}

		_, err := newUC(repo).AcceptQuote(context.Background(), id)

		assert.ErrorIs(t, err, domain.ErrInvalidTransition, state)
		assert.Empty(t, repo.marked, state)
	}
}

func TestRejectAndCancelQuote_MoveAnApprovedQuote(t *testing.T) {
	for state, call := range map[string]func(*quoteUseCase, context.Context, string) (domain.Quote, error){
		domain.StateRejected:  (*quoteUseCase).RejectQuote,
		domain.StateCancelled: (*quoteUseCase).CancelQuote,
	} {
		id := uuid.NewString()
		repo := &fakeRepo{quote: approvedQuote(id, t0.Add(time.Hour))}

		q, err := call(newUC(repo), context.Background(), id)

		require.NoError(t, err, state)
		assert.Equal(t, state, q.State)
		assert.Equal(t, []string{state}, repo.closed)
		assert.Empty(t, repo.events, "no event is published for a rejection or cancellation")
	}
}

func TestRejectAndCancelQuote_AreIdempotent(t *testing.T) {
	for state, call := range map[string]func(*quoteUseCase, context.Context, string) (domain.Quote, error){
		domain.StateRejected:  (*quoteUseCase).RejectQuote,
		domain.StateCancelled: (*quoteUseCase).CancelQuote,
	} {
		id := uuid.NewString()
		repo := &fakeRepo{quote: domain.Quote{ID: id, State: state, ValidUntil: t0.Add(-time.Hour)}}

		q, err := call(newUC(repo), context.Background(), id)

		require.NoError(t, err, state)
		assert.Equal(t, state, q.State)
		assert.Empty(t, repo.closed, "a repeated transition is not written again")
	}
}

func TestRejectAndCancelQuote_FromAnotherFinalStateIsAnInvalidTransition(t *testing.T) {
	cases := []struct {
		stored string
		call   func(*quoteUseCase, context.Context, string) (domain.Quote, error)
	}{
		{domain.StateAccepted, (*quoteUseCase).RejectQuote},
		{domain.StateAccepted, (*quoteUseCase).CancelQuote},
		{domain.StateCancelled, (*quoteUseCase).RejectQuote},
		{domain.StateRejected, (*quoteUseCase).CancelQuote},
	}
	for _, tc := range cases {
		id := uuid.NewString()
		repo := &fakeRepo{quote: domain.Quote{ID: id, State: tc.stored, ValidUntil: t0.Add(time.Hour)}}

		_, err := tc.call(newUC(repo), context.Background(), id)

		assert.ErrorIs(t, err, domain.ErrInvalidTransition, tc.stored)
		assert.Empty(t, repo.closed)
	}
}

func TestRejectAndCancelQuote_PastValidity(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{quote: approvedQuote(id, t0)}

	_, err := newUC(repo).RejectQuote(context.Background(), id)
	assert.ErrorIs(t, err, domain.ErrQuoteExpired, "too late to reject")

	q, err := newUC(repo).CancelQuote(context.Background(), id)
	require.NoError(t, err, "it already reads as cancelled")
	assert.Equal(t, domain.StateCancelled, q.EffectiveState(t0))
	assert.Empty(t, repo.closed)
}

func TestRejectAndCancelQuote_ALostRaceIsJudgedByTheReloadedState(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{quote: approvedQuote(id, t0.Add(time.Hour)), raceState: domain.StateAccepted}
	_, err := newUC(repo).RejectQuote(context.Background(), id)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "a concurrent accept won")

	repo = &fakeRepo{quote: approvedQuote(id, t0.Add(time.Hour)), raceState: domain.StateRejected}
	q, err := newUC(repo).RejectQuote(context.Background(), id)
	require.NoError(t, err, "a concurrent identical request won: same outcome")
	assert.Equal(t, domain.StateRejected, q.State)
}

func TestRejectAndCancelQuote_Failures(t *testing.T) {
	_, err := newUC(&fakeRepo{}).RejectQuote(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = newUC(&fakeRepo{}).CancelQuote(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	id := uuid.NewString()
	boom := errors.New("db down")
	_, err = newUC(&fakeRepo{quote: approvedQuote(id, t0.Add(time.Hour)), markErr: boom}).CancelQuote(context.Background(), id)
	assert.ErrorIs(t, err, boom)

	// The quote cannot be read back after the write.
	repo := &fakeRepo{quote: approvedQuote(id, t0.Add(time.Hour))}
	reads := 0
	_, err = newUC(&readFailsAfterFirst{fakeRepo: repo, reads: &reads, err: boom}).CancelQuote(context.Background(), id)
	assert.ErrorIs(t, err, boom)
}

// readFailsAfterFirst serves the first GetQuote and fails the next ones.
type readFailsAfterFirst struct {
	*fakeRepo
	reads *int
	err   error
}

func (r *readFailsAfterFirst) GetQuote(ctx context.Context, id string) (domain.Quote, error) {
	*r.reads++
	if *r.reads > 1 {
		return domain.Quote{}, r.err
	}
	return r.fakeRepo.GetQuote(ctx, id)
}
