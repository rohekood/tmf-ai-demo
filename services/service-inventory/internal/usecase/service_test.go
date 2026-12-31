package usecase

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/service-inventory/internal/core/domain"
)

var testKeys = func() *erasure.Keys {
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return keys
}()

// fakeConfirmations records the confirmations it is asked to publish.
type fakeConfirmations struct {
	sent []erasure.Confirmation
	err  error
}

func (f *fakeConfirmations) Publish(_ context.Context, c erasure.Confirmation) error {
	f.sent = append(f.sent, c)
	return f.err
}

type fakeRepo struct {
	created   []domain.Service
	calls     int
	createEr  error
	service   domain.Service
	getErr    error
	list      []domain.Service
	listArgs  [3]any
	listTotal int
	// terminated records TerminateForProductOrder's arguments.
	terminated []string
	termAt     time.Time
	termCount  int
	termErr    error
	// endedItems records TerminateServices's arguments.
	endedItems []domain.Target
	endedAt    time.Time
	endCount   int
	endErr     error

	eraseResult domain.ErasureResult
	eraseErr    error
	erased      []string
}

func (f *fakeRepo) EraseCustomer(_ context.Context, id string) (domain.ErasureResult, error) {
	f.erased = append(f.erased, id)
	return f.eraseResult, f.eraseErr
}

func (f *fakeRepo) TerminateServices(_ context.Context, targets []domain.Target, at time.Time) (int, error) {
	f.endedItems, f.endedAt = targets, at
	return f.endCount, f.endErr
}

func (f *fakeRepo) CreateServices(_ context.Context, s []domain.Service) error {
	f.calls++
	f.created = append(f.created, s...)
	return f.createEr
}
func (f *fakeRepo) TerminateForProductOrder(_ context.Context, id string, at time.Time) (int, error) {
	f.terminated = append(f.terminated, id)
	f.termAt = at
	return f.termCount, f.termErr
}
func (f *fakeRepo) GetService(context.Context, string) (domain.Service, error) {
	return f.service, f.getErr
}
func (f *fakeRepo) ListServices(_ context.Context, flt domain.Filter, o, l int) ([]domain.Service, int, error) {
	f.listArgs = [3]any{flt, o, l}
	return f.list, f.listTotal, f.getErr
}

var fixed = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newUC(repo *fakeRepo) *serviceUseCase {
	return &serviceUseCase{repo: repo, keys: testKeys, confirmations: &fakeConfirmations{}, now: func() time.Time { return fixed }}
}

func serviceOrder(state, id string) domain.ServiceOrderEvent {
	return domain.ServiceOrderEvent{
		ServiceOrderID: id, ProductOrderID: uuid.NewString(), SagaID: uuid.NewString(), CustomerID: "c1", State: state,
		Items: []domain.ServiceOrderItem{{ID: "1", Action: "add", SpecificationID: "CFS_HSI"}},
	}
}

func TestStateChanged_ACompletedOrderCreatesItsServices(t *testing.T) {
	repo := &fakeRepo{}

	require.NoError(t, newUC(repo).ServiceOrderStateChanged(context.Background(), serviceOrder("completed", uuid.NewString())))

	require.Len(t, repo.created, 1)
	assert.Equal(t, "c1", repo.created[0].CustomerID)
	assert.Equal(t, "1", repo.created[0].ServiceOrderItemID)
	assert.Equal(t, domain.StateActive, repo.created[0].State)
	assert.Equal(t, fixed, repo.created[0].CreatedAt)
}

// Every state but completed is ignored, an invalid id included: only a completed order can ever
// create a service, so nothing else is worth dead-lettering.
func TestStateChanged_OtherStatesCreateNothing(t *testing.T) {
	for _, state := range []string{"acknowledged", "inProgress", "failed", "cancelled", ""} {
		repo := &fakeRepo{}
		require.NoError(t, newUC(repo).ServiceOrderStateChanged(context.Background(), serviceOrder(state, "not-a-uuid")), state)
		assert.Zero(t, repo.calls, state)
	}
}

func TestStateChanged_FailuresArePropagated(t *testing.T) {
	boom := errors.New("boom")

	t.Run("invalid service order id", func(t *testing.T) {
		repo := &fakeRepo{}
		err := newUC(repo).ServiceOrderStateChanged(context.Background(), serviceOrder("completed", "nope"))
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
		assert.Zero(t, repo.calls)
	})
	t.Run("item without an id", func(t *testing.T) {
		evt := serviceOrder("completed", uuid.NewString())
		evt.Items[0].ID = ""
		repo := &fakeRepo{}
		err := newUC(repo).ServiceOrderStateChanged(context.Background(), evt)
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
		assert.Zero(t, repo.calls)
	})
	t.Run("repository", func(t *testing.T) {
		err := newUC(&fakeRepo{createEr: boom}).ServiceOrderStateChanged(context.Background(), serviceOrder("completed", uuid.NewString()))
		assert.Equal(t, boom, err)
	})
}

func TestGetService(t *testing.T) {
	repo := &fakeRepo{service: domain.Service{ID: "s"}}
	uc := NewServiceUseCase(repo, testKeys, nil)

	_, err := uc.GetService(context.Background(), "not-a-uuid")
	assert.True(t, errors.Is(err, domain.ErrNotFound), "a non-UUID id never reaches the database")

	s, err := uc.GetService(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "s", s.ID)
}

func TestListServices_PassesTheFilterAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []domain.Service{{ID: "s"}}, listTotal: 9}
	f := domain.Filter{CustomerID: "c1", State: "active"}

	got, total, err := NewServiceUseCase(repo, testKeys, nil).ListServices(context.Background(), f, 5, 10)

	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, 9, total)
	assert.Equal(t, [3]any{f, 5, 10}, repo.listArgs)
}

func TestProductOrderCancelled_TerminatesTheServicesOfACancelledOrder(t *testing.T) {
	for _, result := range []string{"cancelled", "already_cancelled"} {
		repo := &fakeRepo{termCount: 2}

		require.NoError(t, newUC(repo).ProductOrderCancelled(context.Background(), domain.ProductOrderCancelledEvent{OrderID: "po-1", Result: result}), result)

		assert.Equal(t, []string{"po-1"}, repo.terminated, result)
		assert.Equal(t, fixed, repo.termAt, result)
	}
}

func TestProductOrderCancelled_NotFoundAndOtherResultsAreIgnored(t *testing.T) {
	for _, result := range []string{"not_found", "", "whatever"} {
		repo := &fakeRepo{}
		// Not even an invalid id is worth dead-lettering when nothing is cancelled.
		require.NoError(t, newUC(repo).ProductOrderCancelled(context.Background(), domain.ProductOrderCancelledEvent{Result: result}), result)
		assert.Empty(t, repo.terminated, result)
	}
}

func TestProductOrderCancelled_Failures(t *testing.T) {
	t.Run("no order id", func(t *testing.T) {
		repo := &fakeRepo{}
		err := newUC(repo).ProductOrderCancelled(context.Background(), domain.ProductOrderCancelledEvent{Result: "cancelled"})
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
		assert.Empty(t, repo.terminated)
	})
	t.Run("repository", func(t *testing.T) {
		boom := errors.New("boom")
		err := newUC(&fakeRepo{termErr: boom}).ProductOrderCancelled(context.Background(), domain.ProductOrderCancelledEvent{OrderID: "po", Result: "cancelled"})
		assert.Equal(t, boom, err)
	})
}

func deleteOrder(id string) domain.ServiceOrderEvent {
	return domain.ServiceOrderEvent{
		ServiceOrderID: id, ProductOrderID: "term-1", CustomerID: "c1", State: "completed",
		Items: []domain.ServiceOrderItem{
			{ID: "1.1", Action: "delete", SpecificationID: "CFS_HSI", Terminates: &domain.Target{ProductOrderID: "po-1", ServiceOrderItemID: "i1.1"}},
			{ID: "1.2", Action: "delete", SpecificationID: "RFS_GPON", Terminates: &domain.Target{ProductOrderID: "po-1", ServiceOrderItemID: "i1.2"}},
		},
	}
}

func TestStateChanged_ACompletedOrderOfDeleteItemsTerminatesTheServicesItNames(t *testing.T) {
	repo := &fakeRepo{endCount: 2}

	require.NoError(t, newUC(repo).ServiceOrderStateChanged(context.Background(), deleteOrder(uuid.NewString())))

	assert.Equal(t, []domain.Target{{ProductOrderID: "po-1", ServiceOrderItemID: "i1.1"}, {ProductOrderID: "po-1", ServiceOrderItemID: "i1.2"}}, repo.endedItems)
	assert.Equal(t, fixed, repo.endedAt)
	assert.Empty(t, repo.created, "a delete creates no service")
}

func TestStateChanged_ATerminationThatCannotBeAppliedIsAnError(t *testing.T) {
	boom := errors.New("boom")
	err := newUC(&fakeRepo{endErr: boom}).ServiceOrderStateChanged(context.Background(), deleteOrder(uuid.NewString()))
	assert.Equal(t, boom, err)

	evt := deleteOrder(uuid.NewString())
	evt.Items[1].Terminates = nil
	repo := &fakeRepo{}
	err = newUC(repo).ServiceOrderStateChanged(context.Background(), evt)
	assert.True(t, errors.Is(err, domain.ErrInvalidEvent), "a delete item naming no service can never be matched")
	assert.Empty(t, repo.endedItems)
}

func TestStateChanged_OtherStatesTerminateNothing(t *testing.T) {
	for _, state := range []string{"acknowledged", "inProgress", "failed", "cancelled"} {
		repo := &fakeRepo{}
		evt := deleteOrder(uuid.NewString())
		evt.State = state
		require.NoError(t, newUC(repo).ServiceOrderStateChanged(context.Background(), evt), state)
		assert.Empty(t, repo.endedItems, state)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// An item whose action is neither add nor delete (modify) is dropped; the operator must be able to
// see which one, and why a completed order left no service.
func TestStateChanged_LogsEachSkippedItemAndAnOrderThatCreatesNoService(t *testing.T) {
	buf := captureLog(t)
	id := uuid.NewString()
	evt := serviceOrder("completed", id)
	evt.CustomerID = "cust-secret-42"
	evt.Items = []domain.ServiceOrderItem{{ID: "7", Action: "modify"}, {ID: "8", Action: "noChange"}}

	require.NoError(t, newUC(&fakeRepo{}).ServiceOrderStateChanged(context.Background(), evt))

	out := buf.String()
	assert.Contains(t, out, "service order item skipped")
	assert.Contains(t, out, `"itemId":"7"`)
	assert.Contains(t, out, `"itemId":"8"`)
	assert.Contains(t, out, `"action":"modify"`)
	assert.Contains(t, out, "completed service order creates no service")
	assert.Contains(t, out, `"serviceOrderId":"`+id+`"`)
	assert.NotContains(t, out, "cust-secret-42", "no customer id in the log")
}

func TestStateChanged_NothingToLogWhenEveryItemIsAnAdd(t *testing.T) {
	buf := captureLog(t)

	require.NoError(t, newUC(&fakeRepo{}).ServiceOrderStateChanged(context.Background(), serviceOrder("completed", uuid.NewString())))

	assert.NotContains(t, buf.String(), "skipped")
	assert.NotContains(t, buf.String(), "creates no service")
}

func TestStateChanged_ADeleteItemIsNotSkippedButCreatesNoService(t *testing.T) {
	buf := captureLog(t)
	evt := serviceOrder("completed", uuid.NewString())
	evt.Items = []domain.ServiceOrderItem{{ID: "9", Action: "delete", Terminates: &domain.Target{ProductOrderID: "p", ServiceOrderItemID: "1"}}}

	require.NoError(t, newUC(&fakeRepo{endCount: 1}).ServiceOrderStateChanged(context.Background(), evt))

	assert.NotContains(t, buf.String(), "item skipped")
	assert.Contains(t, buf.String(), "completed service order creates no service")
}

func TestEraseCustomer_ErasesThenConfirmsWithTheRefAndTheCounts(t *testing.T) {
	repo := &fakeRepo{eraseResult: domain.ErasureResult{Services: 3, AuditRows: 5}}
	conf := &fakeConfirmations{}
	uc := &serviceUseCase{repo: repo, keys: testKeys, confirmations: conf, now: func() time.Time { return fixed }}

	require.NoError(t, uc.EraseCustomer(context.Background(), "cust-1"))

	assert.Equal(t, []string{"cust-1"}, repo.erased)
	require.Len(t, conf.sent, 1)
	c := conf.sent[0]
	assert.Equal(t, testKeys.CustomerRef("cust-1"), c.CustomerRef)
	assert.NotContains(t, c.CustomerRef, "cust-1")
	assert.Equal(t, "service-inventory", c.Service)
	assert.Equal(t, erasure.OutcomeErased, c.Outcome)
	assert.Equal(t, fixed, c.ErasedAt)
	assert.Equal(t, map[string]int64{"services": 3, "audit.logged_actions": 5}, c.Counts)
}

func TestEraseCustomer_ANothingFoundErasureStillConfirms(t *testing.T) {
	conf := &fakeConfirmations{}
	uc := &serviceUseCase{repo: &fakeRepo{}, keys: testKeys, confirmations: conf, now: time.Now}

	require.NoError(t, uc.EraseCustomer(context.Background(), "cust-1"))

	require.Len(t, conf.sent, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, conf.sent[0].Outcome, "also a rerun: the first confirmation may have been lost")
}

func TestEraseCustomer_FailuresAreReturnedForARetry(t *testing.T) {
	boom := errors.New("boom")
	t.Run("repository publishes nothing", func(t *testing.T) {
		conf := &fakeConfirmations{}
		uc := &serviceUseCase{repo: &fakeRepo{eraseErr: boom}, keys: testKeys, confirmations: conf, now: time.Now}
		assert.Equal(t, boom, uc.EraseCustomer(context.Background(), "c"))
		assert.Empty(t, conf.sent)
	})
	t.Run("confirmation", func(t *testing.T) {
		uc := &serviceUseCase{repo: &fakeRepo{}, keys: testKeys, confirmations: &fakeConfirmations{err: boom}, now: time.Now}
		assert.Equal(t, boom, uc.EraseCustomer(context.Background(), "c"))
	})
	t.Run("blank id", func(t *testing.T) {
		conf := &fakeConfirmations{}
		uc := &serviceUseCase{repo: &fakeRepo{}, keys: testKeys, confirmations: conf, now: time.Now}
		assert.ErrorIs(t, uc.EraseCustomer(context.Background(), ""), erasure.ErrInvalidCustomerID)
		assert.Empty(t, conf.sent)
	})
}
