package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

type fakeRepo struct {
	created   []domain.Agreement
	calls     int
	createEr  error
	agreement domain.Agreement
	getErr    error
	list      []domain.Agreement
	listArgs  [3]any

	saved     []domain.Agreement
	savedFrom []string
	saveErr   error
}

func (f *fakeRepo) CreateAgreement(_ context.Context, a domain.Agreement) error {
	f.calls++
	f.created = append(f.created, a)
	return f.createEr
}
func (f *fakeRepo) GetAgreement(context.Context, string) (domain.Agreement, error) {
	return f.agreement, f.getErr
}
func (f *fakeRepo) ListAgreements(_ context.Context, flt ports.Filter, o, l int) ([]domain.Agreement, error) {
	f.listArgs = [3]any{flt, o, l}
	return f.list, f.getErr
}
func (f *fakeRepo) SaveSignature(_ context.Context, a domain.Agreement, from string) error {
	f.saved = append(f.saved, a)
	f.savedFrom = append(f.savedFrom, from)
	return f.saveErr
}

var fixed = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

const validity = 30 * 24 * time.Hour

func newUC(repo *fakeRepo) *agreementUseCase {
	return &agreementUseCase{repo: repo, now: func() time.Time { return fixed }, validity: validity}
}

func completed(orderID string) domain.OrderCompletedEvent {
	return domain.OrderCompletedEvent{
		SagaID: uuid.NewString(), OrderID: orderID, CustomerID: "c1",
		Items: []byte(`[{"id":"i1","offeringId":"o"}]`),
	}
}

func TestOrderCompleted_CreatesTheAgreementOfTheOrder(t *testing.T) {
	repo := &fakeRepo{}
	orderID := uuid.NewString()

	require.NoError(t, newUC(repo).OrderCompleted(context.Background(), completed(orderID)))

	require.Len(t, repo.created, 1)
	assert.Equal(t, "c1", repo.created[0].CustomerID)
	assert.Equal(t, orderID, repo.created[0].OrderID)
	assert.Equal(t, []domain.Item{{ID: "i1", OfferingID: "o"}}, repo.created[0].Items)
	assert.Equal(t, fixed, repo.created[0].CreatedAt)
	assert.Equal(t, fixed.Add(validity), repo.created[0].ValidUntil)
}

func TestOrderCompleted_AnInvalidOrderIdIsRejected(t *testing.T) {
	repo := &fakeRepo{}

	err := newUC(repo).OrderCompleted(context.Background(), completed("nope"))

	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
	assert.Zero(t, repo.calls)
}

func TestOrderCompleted_FailuresArePropagated(t *testing.T) {
	orderID := uuid.NewString()
	boom := errors.New("boom")

	t.Run("bad items", func(t *testing.T) {
		evt := completed(orderID)
		evt.Items = []byte(`{}`)
		repo := &fakeRepo{}
		err := newUC(repo).OrderCompleted(context.Background(), evt)
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
		assert.Zero(t, repo.calls)
	})
	t.Run("repository", func(t *testing.T) {
		err := newUC(&fakeRepo{createEr: boom}).OrderCompleted(context.Background(), completed(orderID))
		assert.Equal(t, boom, err)
	})
}

func TestGetAgreement(t *testing.T) {
	repo := &fakeRepo{agreement: domain.Agreement{ID: "p"}}
	uc := NewAgreementUseCase(repo, validity)

	p, err := uc.GetAgreement(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "p", p.ID)
}

func TestListAgreements_PassesTheFilterAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []domain.Agreement{{ID: "p"}}}

	got, err := NewAgreementUseCase(repo, validity).ListAgreements(context.Background(), ports.Filter{CustomerID: "c1"}, 5, 10)

	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, [3]any{ports.Filter{CustomerID: "c1"}, 5, 10}, repo.listArgs)
}

func TestSignAgreement(t *testing.T) {
	id := uuid.NewString()
	open := domain.Agreement{ID: id, SignatureState: domain.SignatureAwaiting, ValidUntil: fixed.Add(time.Hour)}

	t.Run("signs and saves against the state it read", func(t *testing.T) {
		repo := &fakeRepo{agreement: open}
		got, err := newUC(repo).SignAgreement(context.Background(), id, "signed", "written")
		require.NoError(t, err)
		assert.Equal(t, domain.SignatureSigned, got.SignatureState)
		assert.Equal(t, domain.RepresentationWritten, got.SignatureRepresentation)
		require.Len(t, repo.saved, 1)
		assert.Equal(t, got, repo.saved[0])
		assert.Equal(t, []string{domain.SignatureAwaiting}, repo.savedFrom)
	})
	t.Run("a repeated answer is not saved again", func(t *testing.T) {
		signed := open
		signed.SignatureState = domain.SignatureSigned
		repo := &fakeRepo{agreement: signed}
		got, err := newUC(repo).SignAgreement(context.Background(), id, "signed", "")
		require.NoError(t, err)
		assert.Equal(t, signed, got)
		assert.Empty(t, repo.saved)
	})
	t.Run("refusals", func(t *testing.T) {
		repo := &fakeRepo{agreement: open}
		_, err := newUC(repo).SignAgreement(context.Background(), id, "approved", "")
		assert.True(t, errors.Is(err, domain.ErrInvalidSignature))
		assert.Empty(t, repo.saved)
	})
	t.Run("unknown agreement", func(t *testing.T) {
		_, err := newUC(&fakeRepo{getErr: domain.ErrNotFound}).SignAgreement(context.Background(), id, "signed", "")
		assert.True(t, errors.Is(err, domain.ErrNotFound))
	})
	t.Run("answered concurrently", func(t *testing.T) {
		repo := &fakeRepo{agreement: open, saveErr: domain.ErrInvalidTransition}
		_, err := newUC(repo).SignAgreement(context.Background(), id, "declined", "")
		assert.True(t, errors.Is(err, domain.ErrInvalidTransition))
	})
}

// Every customer id the use case writes or matches is canonical, so an erase by the canonical id
// finds it (PERSONAL_DATA.md 4.13).
func TestCustomerIDsAreCanonical(t *testing.T) {
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	repo := &fakeRepo{}
	evt := completed(uuid.NewString())
	evt.CustomerID = "{" + upper + "}"

	require.NoError(t, newUC(repo).OrderCompleted(context.Background(), evt))
	assert.Equal(t, lower, repo.created[0].CustomerID)

	_, err := newUC(repo).ListAgreements(context.Background(), ports.Filter{CustomerID: " " + upper + " "}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, ports.Filter{CustomerID: lower}, repo.listArgs[0])
}

// An agreement anonymised by an erase belongs to nobody: it cannot be signed or declined.
func TestSignAgreement_RefusesAnAnonymisedAgreement(t *testing.T) {
	repo := &fakeRepo{agreement: domain.Agreement{ID: "a", CustomerID: "erased-0b0b3b3e-5d5a-4a4a-8a8a-1c1c1c1c1c1c", SignatureState: domain.SignatureAwaiting, ValidUntil: fixed.Add(time.Hour)}}

	_, err := newUC(repo).SignAgreement(context.Background(), "a", "signed", "")

	assert.ErrorIs(t, err, domain.ErrCustomerErased)
	assert.Empty(t, repo.saved)
}
