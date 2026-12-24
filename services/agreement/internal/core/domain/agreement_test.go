package domain_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/agreement/internal/core/domain"
)

var now = time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))

const year = 365 * 24 * time.Hour

func TestAgreementOf_AwaitingSignatureForTheOrderAndItsItems(t *testing.T) {
	order := domain.Order{ID: "o1", SagaID: "s1", CustomerID: "c1",
		Items: []byte(`[{"id":"i1","offeringId":"off-1","quantity":3},{"id":"i2","offeringId":"off-2"}]`)}

	got, err := domain.AgreementOf(order, now, year)

	require.NoError(t, err)
	assert.NotEmpty(t, got.ID)
	assert.Equal(t, "o1", got.OrderID)
	assert.Equal(t, "s1", got.SagaID)
	assert.Equal(t, "c1", got.CustomerID)
	assert.Equal(t, "Customer agreement for order o1", got.Name)
	assert.Equal(t, domain.TypeCustomer, got.Type)
	assert.Equal(t, 1, got.Version)
	assert.Equal(t, []domain.Item{{ID: "i1", OfferingID: "off-1"}, {ID: "i2", OfferingID: "off-2"}}, got.Items)
	assert.Equal(t, domain.StandardTerms(), got.Terms)
	assert.Equal(t, now.UTC(), got.ValidFrom)
	assert.Equal(t, now.UTC().Add(year), got.ValidUntil)
	assert.Equal(t, domain.SignatureAwaiting, got.SignatureState)
	assert.Empty(t, got.SignatureRepresentation)
	assert.Nil(t, got.SignedAt)
	assert.Equal(t, domain.StatusInProgress, got.Status())
	assert.Equal(t, now.UTC(), got.CreatedAt)
}

func TestAgreementOf_AnItemWithoutAnIdIsKeyedByItsPosition(t *testing.T) {
	got, err := domain.AgreementOf(domain.Order{ID: "o1", Items: []byte(`[{"offeringId":"a"},{"offeringId":"b"}]`)}, now, year)

	require.NoError(t, err)
	assert.Equal(t, "0", got.Items[0].ID)
	assert.Equal(t, "1", got.Items[1].ID)
}

func TestAgreementOf_NoItemsStillYieldAnAgreement(t *testing.T) {
	for _, items := range []string{"", "[]", "null"} {
		got, err := domain.AgreementOf(domain.Order{ID: "o1", Items: []byte(items)}, now, year)
		require.NoError(t, err, items)
		assert.Empty(t, got.Items, items)
		assert.NotEmpty(t, got.Terms, items)
	}
}

func TestAgreementOf_ItemsThatAreNotAListAreInvalid(t *testing.T) {
	_, err := domain.AgreementOf(domain.Order{ID: "o1", Items: []byte(`{"not":"a list"}`)}, now, year)

	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func awaiting(t *testing.T) domain.Agreement {
	t.Helper()
	a, err := domain.AgreementOf(domain.Order{ID: "o1"}, now, year)
	require.NoError(t, err)
	return a
}

func TestSign_SignedAndDeclinedAnswerTheAgreement(t *testing.T) {
	later := now.Add(time.Hour)
	cases := []struct {
		state, representation, wantRepresentation, wantStatus string
	}{
		{domain.SignatureSigned, "", domain.RepresentationDigital, domain.StatusApproved},
		{domain.SignatureSigned, domain.RepresentationWritten, domain.RepresentationWritten, domain.StatusApproved},
		{domain.SignatureDeclined, domain.RepresentationDigital, domain.RepresentationDigital, domain.StatusRejected},
	}
	for _, tc := range cases {
		a, changed, err := awaiting(t).Sign(tc.state, tc.representation, later)

		require.NoError(t, err, tc.state)
		assert.True(t, changed)
		assert.Equal(t, tc.state, a.SignatureState)
		assert.Equal(t, tc.wantRepresentation, a.SignatureRepresentation)
		assert.Equal(t, tc.wantStatus, a.Status())
		require.NotNil(t, a.SignedAt)
		assert.Equal(t, later.UTC(), *a.SignedAt)
		assert.Equal(t, later.UTC(), a.UpdatedAt)
	}
}

func TestSign_ARepeatedAnswerChangesNothing(t *testing.T) {
	signed, _, err := awaiting(t).Sign(domain.SignatureSigned, "", now.Add(time.Hour))
	require.NoError(t, err)

	again, changed, err := signed.Sign(domain.SignatureSigned, domain.RepresentationWritten, now.Add(2*time.Hour))

	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, signed, again, "the first answer, its date and its representation are kept")
}

func TestSign_AnAnsweredAgreementCannotBeAnsweredTheOtherWay(t *testing.T) {
	signed, _, err := awaiting(t).Sign(domain.SignatureSigned, "", now)
	require.NoError(t, err)

	_, changed, err := signed.Sign(domain.SignatureDeclined, "", now)

	assert.True(t, errors.Is(err, domain.ErrInvalidTransition))
	assert.False(t, changed)
}

func TestSign_PastItsValidityTheAgreementCannotBeAnswered(t *testing.T) {
	a := awaiting(t)

	_, _, err := a.Sign(domain.SignatureSigned, "", a.ValidUntil.Add(time.Nanosecond))
	assert.True(t, errors.Is(err, domain.ErrExpired))

	_, _, err = a.Sign(domain.SignatureSigned, "", a.ValidUntil)
	assert.NoError(t, err, "the last instant of the validity still counts")
}

func TestSign_RefusesAnythingButSignedOrDeclined(t *testing.T) {
	for _, state := range []string{"", "awaiting", "approved", "SIGNED"} {
		_, _, err := awaiting(t).Sign(state, "", now)
		assert.True(t, errors.Is(err, domain.ErrInvalidSignature), state)
	}
	_, _, err := awaiting(t).Sign(domain.SignatureSigned, "carrier-pigeon", now)
	assert.True(t, errors.Is(err, domain.ErrInvalidSignature))
}

func TestStatus(t *testing.T) {
	assert.Equal(t, domain.StatusInProgress, domain.Agreement{}.Status())
	assert.Equal(t, domain.StatusApproved, domain.Agreement{SignatureState: domain.SignatureSigned}.Status())
	assert.Equal(t, domain.StatusRejected, domain.Agreement{SignatureState: domain.SignatureDeclined}.Status())
}

func TestOrderCompletedEvent_Validate(t *testing.T) {
	assert.NoError(t, domain.OrderCompletedEvent{OrderID: "0b1c1a52-6a43-4b0c-9a35-9f1d8f2f5a10"}.Validate())
	err := domain.OrderCompletedEvent{OrderID: "nope"}.Validate()
	require.Error(t, err)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
}

func TestPermanent(t *testing.T) {
	assert.True(t, domain.Permanent(domain.ErrInvalidEvent))
	assert.True(t, domain.Permanent(fmt.Errorf("read order: %w", domain.ErrOrderNotFound)))
	assert.True(t, domain.Permanent(fmt.Errorf("read order: %w", domain.ErrOrderRejected)))
	assert.False(t, domain.Permanent(errors.New("connection refused")))
	assert.False(t, domain.Permanent(nil))
}

func TestTimesAreKeptAtTheDatabasePrecision(t *testing.T) {
	precise := time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.UTC)
	a, err := domain.AgreementOf(domain.Order{ID: "o1"}, precise, year)
	require.NoError(t, err)
	assert.Equal(t, 123456000, a.CreatedAt.Nanosecond())
	assert.Equal(t, 123456000, a.ValidFrom.Nanosecond())

	signed, _, err := a.Sign(domain.SignatureSigned, "", precise.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, 123456000, signed.SignedAt.Nanosecond())
	assert.Equal(t, 123456000, signed.UpdatedAt.Nanosecond())
}
