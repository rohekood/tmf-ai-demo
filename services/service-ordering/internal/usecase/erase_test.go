package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

const (
	upperID = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	lowerID = "0a1b2c3d-0000-4000-8000-abcdef012345"
)

func eraseKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	require.NoError(t, err)
	return keys
}

// fakeStore records the calls of the erase and fails on demand.
type fakeStore struct {
	calls     []string
	res       domain.ErasureResult
	erased    bool
	fail      map[string]error
	ids       []string
	tombstone string
	confirmed []erasure.Confirmation
	user      any
	system    int
}

func (s *fakeStore) note(ctx context.Context, name string) error {
	if s.user == nil {
		s.user = ctx.Value(rabbitmq.ContextKeyUserID)
	}
	s.calls = append(s.calls, name)
	return s.fail[name]
}

func (s *fakeStore) IsErased(ctx context.Context, id string) (bool, error) {
	return s.erased, s.note(ctx, "is-erased:"+id)
}

func (s *fakeStore) ActAsSystem(ctx context.Context) error {
	s.system++
	return s.note(ctx, "system")
}

func (s *fakeStore) Erase(ctx context.Context, ids []string, tombstone string) (domain.ErasureResult, error) {
	s.ids, s.tombstone = ids, tombstone
	return s.res, s.note(ctx, "erase")
}

func (s *fakeStore) RecordErased(ctx context.Context, _ string) error { return s.note(ctx, "record") }

func (s *fakeStore) QueueConfirmation(ctx context.Context, c erasure.Confirmation) error {
	s.confirmed = append(s.confirmed, c)
	return s.note(ctx, "queue")
}

func newEraser(t *testing.T, s *fakeStore) *usecase.EraseCustomer {
	t.Helper()
	return usecase.NewEraseCustomer(s, &fakeTM{}, eraseKeys(t), func() time.Time { return t0 })
}

func TestEraseCustomer_ErasesRecordsAndQueuesTheConfirmationAsTheSystem(t *testing.T) {
	s := &fakeStore{res: domain.ErasureResult{Orders: 2, Items: 1, AuditRows: 5, OutboxRows: 3}}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, lowerID)

	require.NoError(t, newEraser(t, s).EraseCustomer(ctx, "cust-1"))

	assert.Equal(t, []string{"erase", "record", "queue"}, s.calls)
	assert.Equal(t, "system.service-ordering", s.user, "the user of the message is replaced")
	assert.Equal(t, []string{"cust-1"}, s.ids)
	assert.True(t, erasure.IsTombstoneID(s.tombstone))
	require.Len(t, s.confirmed, 1)
	c := s.confirmed[0]
	assert.Equal(t, "service-ordering", c.Service)
	assert.Equal(t, erasure.OutcomeErased, c.Outcome)
	assert.Equal(t, map[string]int64{"service_orders": 2, "service_order_items": 1, "audit.logged_actions": 5, "outbox_events": 3}, c.Counts)
	assert.Equal(t, eraseKeys(t).CustomerRef("cust-1"), c.CustomerRef)
}

func TestEraseCustomer_NothingFound(t *testing.T) {
	s := &fakeStore{}
	require.NoError(t, newEraser(t, s).EraseCustomer(context.Background(), "cust-1"))
	assert.Equal(t, erasure.OutcomeNothingFound, s.confirmed[0].Outcome)
}

func TestEraseCustomer_SearchesEveryFormOfTheIDAndConfirmsTheCanonicalOne(t *testing.T) {
	s := &fakeStore{}
	require.NoError(t, newEraser(t, s).EraseCustomer(context.Background(), " "+upperID+" "))
	assert.Equal(t, []string{lowerID, upperID}, s.ids)
	assert.Equal(t, eraseKeys(t).CustomerRef(lowerID), s.confirmed[0].CustomerRef)
}

func TestEraseCustomer_AFailureIsReturnedAndNothingAfterItRuns(t *testing.T) {
	boom := errors.New("boom")
	for _, step := range []string{"erase", "record", "queue"} {
		s := &fakeStore{fail: map[string]error{step: boom}}
		assert.ErrorIs(t, newEraser(t, s).EraseCustomer(context.Background(), "cust-1"), boom, step)
	}
}

func TestEraseCustomer_ABlankIDCannotBeConfirmed(t *testing.T) {
	s := &fakeStore{}
	assert.Error(t, newEraser(t, s).EraseCustomer(context.Background(), ""))
	assert.Empty(t, s.confirmed)
}

// A command for an erased customer is stored under a tombstone id without the place, as the system.
func TestCreateOrder_ForAnErasedCustomerIsStoredAnonymised(t *testing.T) {
	store := &fakeStore{erased: true}
	repo, pub := newRepo(), &fakePub{}
	svc := usecase.New(repo, &fakeTM{}, pub, usecase.WithClock(func() time.Time { return t0 }), usecase.WithErasureGuard(store))
	r := request()
	r.CustomerID = upperID
	r.Items[0].Characteristics = []domain.Characteristic{{Name: "SiteID", Value: "place-1"}, {Name: "QoS", Value: "BE"}}

	o, created, err := svc.CreateOrder(context.Background(), r)

	require.NoError(t, err)
	assert.True(t, created)
	assert.True(t, o.IsAnonymised())
	assert.Equal(t, []domain.Characteristic{{Name: "QoS", Value: "BE"}}, o.Items[0].Characteristics)
	assert.Equal(t, []string{"is-erased:" + lowerID, "system"}, store.calls)
	assert.Equal(t, o.CustomerID, pub.events[0].order.CustomerID)
}

func TestCreateOrder_ForACustomerWhoWasNotErasedKeepsTheCanonicalID(t *testing.T) {
	store := &fakeStore{}
	repo := newRepo()
	svc := usecase.New(repo, &fakeTM{}, &fakePub{}, usecase.WithClock(func() time.Time { return t0 }), usecase.WithErasureGuard(store))
	r := request()
	r.CustomerID = upperID

	o, _, err := svc.CreateOrder(context.Background(), r)

	require.NoError(t, err)
	assert.Equal(t, lowerID, o.CustomerID)
	assert.Equal(t, []string{"is-erased:" + lowerID}, store.calls)
}

func TestCreateOrder_AnOrderWithoutACustomerNeedsNoLedgerCheck(t *testing.T) {
	store := &fakeStore{}
	svc := usecase.New(newRepo(), &fakeTM{}, &fakePub{}, usecase.WithErasureGuard(store))
	_, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)
	assert.Empty(t, store.calls)
}

func TestCreateOrder_TheGuardFailingFailsTheCreate(t *testing.T) {
	boom := errors.New("boom")
	for _, step := range []string{"is-erased:cust-1", "system"} {
		store := &fakeStore{erased: true, fail: map[string]error{step: boom}}
		svc := usecase.New(newRepo(), &fakeTM{}, &fakePub{}, usecase.WithErasureGuard(store))
		r := request()
		r.CustomerID = "cust-1"
		_, _, err := svc.CreateOrder(context.Background(), r)
		assert.ErrorIs(t, err, boom, step)
	}
}
