package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
	"tmf/services/credit-check/internal/usecase"
)

func ptr[T any](v T) *T { return &v }

func ucWithExemptions(store *fakeStore, bureau *fakeBureau, ex *fakeExemptions) *usecase.AssessCredit {
	return usecase.NewAssessCredit(mustPolicy(nil, map[string]domain.Limits{"GBP": {ArrearsLargeFrom: 85, ArrearsHardLimit: 430, HighCommitmentFrom: 215}}),
		store, ex, bureau, time.Second, discard(), func() time.Time { return now })
}

// An active exemption of the store approves without scoring: no history, no bureau, whatever the
// record says.
func TestAssessApprovesACustomerWithAnActiveExemption(t *testing.T) {
	store, bureau := &fakeStore{byCustomer: map[string]domain.CreditHistory{"c-1": {DefaultsLast24Months: 5, ArrearsAmount: 900}}}, &fakeBureau{err: errors.New("down")}
	ex := &fakeExemptions{byCustomer: map[string][]domain.Exemption{
		"c-1": {{CustomerID: "c-1", Currency: domain.AllCurrencies, ValidFrom: now.Add(-time.Hour)}},
	}}
	got, err := ucWithExemptions(store, bureau, ex).Assess(context.Background(), domain.Request{CustomerID: "c-1", MonthlyAmount: 900})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	assert.Equal(t, []domain.Reason{domain.ReasonExempt}, got.Reasons)
	assert.Equal(t, 0, got.Score)
	assert.Equal(t, []string{"c-1"}, ex.reads)
	assert.Empty(t, store.lookups)
	assert.Empty(t, bureau.queries)
}

// An exemption that does not apply now (revoked, outside its window, other currency, other
// customer) leaves the customer scored on the record.
func TestAssessIgnoresAnExemptionThatDoesNotApply(t *testing.T) {
	revokedAt := now.Add(-time.Minute)
	valid := domain.Exemption{CustomerID: "c-1", Currency: "EUR", ValidFrom: now.Add(-time.Hour)}
	cases := map[string]domain.Exemption{
		"revoked":          {CustomerID: "c-1", Currency: "EUR", ValidFrom: now.Add(-time.Hour), RevokedAt: &revokedAt},
		"not yet valid":    {CustomerID: "c-1", Currency: "EUR", ValidFrom: now.Add(time.Second)},
		"expired":          {CustomerID: "c-1", Currency: "EUR", ValidFrom: now.Add(-time.Hour), ValidUntil: ptr(now)},
		"another market":   {CustomerID: "c-1", Currency: "GBP", ValidFrom: now.Add(-time.Hour)},
		"another customer": {CustomerID: "c-2", Currency: "EUR", ValidFrom: now.Add(-time.Hour)},
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeStore{byCustomer: map[string]domain.CreditHistory{"c-1": {DefaultsLast24Months: 2}}}
			ex := &fakeExemptions{byCustomer: map[string][]domain.Exemption{"c-1": {e}}}
			got, err := ucWithExemptions(store, &fakeBureau{}, ex).Assess(context.Background(), domain.Request{CustomerID: "c-1", Currency: "EUR"})
			require.NoError(t, err)
			assert.Equal(t, domain.Declined, got.Decision)
			assert.Equal(t, []string{"c-1"}, store.lookups)
		})
	}
	// Control: the same record with a valid exemption is approved.
	ex := &fakeExemptions{byCustomer: map[string][]domain.Exemption{"c-1": {valid}}}
	got, err := ucWithExemptions(&fakeStore{}, &fakeBureau{}, ex).Assess(context.Background(), domain.Request{CustomerID: "c-1", Currency: "EUR"})
	require.NoError(t, err)
	assert.Equal(t, []domain.Reason{domain.ReasonExempt}, got.Reasons)
}

// An exemption for the request's currency, or for all of them, applies; the request's currency is read
// normalised.
func TestAssessMatchesTheExemptionsCurrency(t *testing.T) {
	ex := &fakeExemptions{byCustomer: map[string][]domain.Exemption{
		"gbp-only": {{CustomerID: "gbp-only", Currency: "GBP", ValidFrom: now.Add(-time.Hour)}},
	}}
	uc := ucWithExemptions(&fakeStore{byCustomer: map[string]domain.CreditHistory{"gbp-only": {DefaultsLast24Months: 3}}}, &fakeBureau{}, ex)
	got, err := uc.Assess(context.Background(), domain.Request{CustomerID: "gbp-only", Currency: " gbp "})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	got, err = uc.Assess(context.Background(), domain.Request{CustomerID: "gbp-only"})
	require.NoError(t, err)
	assert.Equal(t, domain.Declined, got.Decision, "a blank currency is EUR, which the GBP exemption does not cover")
}

// An exemption never waves through a request that is refused: an unsupported currency or an
// invalid request, even with an exemption for all currencies.
func TestAssessRefusesAnExemptCustomerInACurrencyWithoutLimits(t *testing.T) {
	ex := &fakeExemptions{byCustomer: map[string][]domain.Exemption{"vip": {{CustomerID: "vip", Currency: domain.AllCurrencies, ValidFrom: now.Add(-time.Hour)}}}}
	uc := ucWithExemptions(&fakeStore{}, &fakeBureau{}, ex)
	_, err := uc.Assess(context.Background(), domain.Request{CustomerID: "vip", Currency: "USD"})
	require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)
	_, err = uc.Assess(context.Background(), domain.Request{Currency: "EUR"})
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
	assert.Empty(t, ex.reads, "nothing is read for a refused request")
}

// An exemption store that cannot be read is an error: not a scored approval, not an exemption.
func TestAssessFailsClosedWhenTheExemptionsCannotBeRead(t *testing.T) {
	ex := &fakeExemptions{err: errors.New("db down")}
	_, err := ucWithExemptions(&fakeStore{}, &fakeBureau{}, ex).Assess(context.Background(), domain.Request{CustomerID: "c-1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read credit exemptions")
}

// The stand-in list still approves in every currency and does not read the store.
func TestAssessStandInExemptionSkipsTheStore(t *testing.T) {
	ex := &fakeExemptions{err: errors.New("never read")}
	uc := usecase.NewAssessCredit(mustPolicy([]string{"vip"}, nil), &fakeStore{}, ex, &fakeBureau{}, time.Second, discard(), func() time.Time { return now })
	got, err := uc.Assess(context.Background(), domain.Request{CustomerID: "vip"})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	assert.Empty(t, ex.reads)
}

// adminStore is an in-memory ports.ExemptionStore for the admin use case.
type adminStore struct {
	created   []domain.Exemption
	actor     string
	revokedID string
	revokedAt time.Time
	queries   []ports.ExemptionQuery
	total     int
	err       error
}

func (a *adminStore) ActiveFor(context.Context, string) ([]domain.Exemption, error) { return nil, nil }
func (a *adminStore) List(_ context.Context, q ports.ExemptionQuery) ([]domain.Exemption, int, error) {
	a.queries = append(a.queries, q)
	return a.created, a.total, a.err
}
func (a *adminStore) Create(_ context.Context, actor string, e domain.Exemption) (domain.Exemption, error) {
	a.actor = actor
	if a.err != nil {
		return domain.Exemption{}, a.err
	}
	e.ID = "id-1"
	a.created = append(a.created, e)
	return e, nil
}
func (a *adminStore) Revoke(_ context.Context, actor, id string, at time.Time) (domain.Exemption, error) {
	a.actor, a.revokedID, a.revokedAt = actor, id, at
	return domain.Exemption{ID: id, CustomerID: "c-1", RevokedAt: &at, RevokedBy: actor}, a.err
}

func TestGrantValidatesStoresAndLogs(t *testing.T) {
	store := &adminStore{}
	var buf bytes.Buffer
	uc := usecase.NewManageExemptions(store, slog.New(slog.NewJSONHandler(&buf, nil)), func() time.Time { return now })

	got, err := uc.Grant(context.Background(), "op-1", ports.ExemptionGrant{CustomerID: " c-1 ", Currency: "eur", Reason: "VIP"})
	require.NoError(t, err)
	assert.Equal(t, "id-1", got.ID)
	assert.Equal(t, "op-1", store.actor)
	assert.Equal(t, "op-1", got.GrantedBy, "the grantor is the caller, never the body")
	assert.Equal(t, "c-1", got.CustomerID)
	assert.Equal(t, "EUR", got.Currency)
	assert.Equal(t, now, got.ValidFrom)
	assert.Contains(t, buf.String(), `"exemptionId":"id-1"`)
	assert.Contains(t, buf.String(), `"grantedBy":"op-1"`)
	assert.Equal(t, now, uc.Now())

	_, err = uc.Grant(context.Background(), "op-1", ports.ExemptionGrant{CustomerID: "c-1"})
	require.ErrorIs(t, err, domain.ErrInvalidExemption)
	assert.Len(t, store.created, 1, "an invalid grant stores nothing")
}

func TestGrantReportsAStoreFailure(t *testing.T) {
	uc := usecase.NewManageExemptions(&adminStore{err: errors.New("db down")}, discard(), func() time.Time { return now })
	_, err := uc.Grant(context.Background(), "op-1", ports.ExemptionGrant{CustomerID: "c-1", Reason: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "store credit exemption")
}

func TestRevokeStampsTheClockAndTheActor(t *testing.T) {
	store := &adminStore{}
	var buf bytes.Buffer
	uc := usecase.NewManageExemptions(store, slog.New(slog.NewJSONHandler(&buf, nil)), func() time.Time { return now })
	got, err := uc.Revoke(context.Background(), "op-2", "id-9")
	require.NoError(t, err)
	assert.Equal(t, "id-9", store.revokedID)
	assert.Equal(t, now, store.revokedAt)
	assert.Equal(t, "op-2", got.RevokedBy)
	assert.Contains(t, buf.String(), `"revokedBy":"op-2"`)

	failing := usecase.NewManageExemptions(&adminStore{err: domain.ErrExemptionNotFound}, discard(), func() time.Time { return now })
	_, err = failing.Revoke(context.Background(), "op-2", "x")
	require.ErrorIs(t, err, domain.ErrExemptionNotFound)
}

func TestListCanonicalisesTheFilterAndDefaultsThePage(t *testing.T) {
	store := &adminStore{}
	uc := usecase.NewManageExemptions(store, discard(), func() time.Time { return now })
	_, _, err := uc.List(context.Background(), ports.ExemptionQuery{CustomerID: "  c-1 "})
	require.NoError(t, err)
	assert.Equal(t, []ports.ExemptionQuery{{CustomerID: "c-1", Now: now, Limit: usecase.DefaultExemptionPage}}, store.queries)
}

func TestListReturnsTheStoresTotal(t *testing.T) {
	store := &adminStore{total: 42}
	uc := usecase.NewManageExemptions(store, discard(), func() time.Time { return now })
	_, total, err := uc.List(context.Background(), ports.ExemptionQuery{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 42, total)
	_, total, err = uc.List(context.Background(), ports.ExemptionQuery{Offset: -1})
	require.Error(t, err)
	assert.Zero(t, total)
}

func TestListPassesTheStatusAndPage(t *testing.T) {
	store := &adminStore{}
	uc := usecase.NewManageExemptions(store, discard(), func() time.Time { return now })
	for _, st := range []domain.ExemptionStatus{domain.ExemptionActive, domain.ExemptionScheduled, domain.ExemptionExpired, domain.ExemptionRevoked} {
		_, _, err := uc.List(context.Background(), ports.ExemptionQuery{Status: st, Limit: usecase.MaxExemptionList, Offset: 20})
		require.NoError(t, err)
	}
	require.Len(t, store.queries, 4)
	assert.Equal(t, ports.ExemptionQuery{Status: domain.ExemptionRevoked, Now: now, Limit: usecase.MaxExemptionList, Offset: 20}, store.queries[3])
}

func TestListRefusesABadStatusOrPage(t *testing.T) {
	store := &adminStore{}
	uc := usecase.NewManageExemptions(store, discard(), func() time.Time { return now })
	for _, q := range []ports.ExemptionQuery{
		{Status: "pending"}, {Limit: -1}, {Limit: usecase.MaxExemptionList + 1}, {Offset: -1},
	} {
		_, _, err := uc.List(context.Background(), q)
		require.ErrorIs(t, err, domain.ErrInvalidExemption, "%+v", q)
	}
	assert.Empty(t, store.queries, "an invalid query reads nothing")
}

func TestListReportsAStoreFailure(t *testing.T) {
	uc := usecase.NewManageExemptions(&adminStore{err: errors.New("db down")}, discard(), func() time.Time { return now })
	_, _, err := uc.List(context.Background(), ports.ExemptionQuery{})
	require.Error(t, err)
}

const (
	ucUpper = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	ucLower = "0a1b2c3d-0000-4000-8000-abcdef012345"
)

// Every lookup and write of a customer id uses its canonical form, so an exemption granted for one
// form of an id is found and erased through another.
func TestAssessLooksUpTheCanonicalCustomerID(t *testing.T) {
	store, bureau := &fakeStore{}, &fakeBureau{}
	ex := &fakeExemptions{byCustomer: map[string][]domain.Exemption{
		ucLower: {{CustomerID: ucLower, Currency: domain.AllCurrencies, ValidFrom: now.Add(-time.Hour)}},
	}}
	got, err := ucWithExemptions(store, bureau, ex).Assess(context.Background(), domain.Request{CustomerID: ucUpper, MonthlyAmount: 100})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	assert.Equal(t, ucLower, got.CustomerID)
	assert.Equal(t, []string{ucLower}, ex.reads)
}

func TestAssessReadsTheHistoryUnderTheCanonicalCustomerID(t *testing.T) {
	store := &fakeStore{byCustomer: map[string]domain.CreditHistory{ucLower: {DefaultsLast24Months: 5}}}
	_, err := ucWithExemptions(store, &fakeBureau{}, &fakeExemptions{}).Assess(context.Background(), domain.Request{CustomerID: ucUpper, MonthlyAmount: 100})
	require.NoError(t, err)
	assert.Equal(t, []string{ucLower}, store.lookups)
}

func TestGrantAndListUseTheCanonicalCustomerID(t *testing.T) {
	store := &adminStore{}
	uc := usecase.NewManageExemptions(store, discard(), func() time.Time { return now })
	_, err := uc.Grant(context.Background(), "op", ports.ExemptionGrant{CustomerID: ucUpper, Reason: "VIP"})
	require.NoError(t, err)
	assert.Equal(t, ucLower, store.created[0].CustomerID)
	_, _, err = uc.List(context.Background(), ports.ExemptionQuery{CustomerID: ucUpper})
	require.NoError(t, err)
	assert.Equal(t, ucLower, store.queries[0].CustomerID)
}
