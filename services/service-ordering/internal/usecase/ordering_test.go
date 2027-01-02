package usecase_test

import (
	"context"
	"errors"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

type published struct {
	order    domain.Order
	previous string
}

// fakeRepo keeps the orders in memory; the fail fields make one call fail.
type fakeRepo struct {
	orders                             map[string]domain.Order
	createErr, findErr, saveErr, lsErr error
	listed                             domain.OrderFilter
	// listOldestFirst makes ListOrders of one product order answer in the opposite order (ties included).
	listOldestFirst bool
	// findErrFrom makes the nth FindOrder call and the later ones fail (0: never).
	findErrFrom, findCalls int
	locked                 []bool
	// requests are the resource order requests in creation order; the err fields make one call fail.
	requests                                         []domain.ResourceRequest
	reqCreateErr, reqFindErr, reqListErr, reqSaveErr error
	// staleListErr and lockErr make the monitor's two lookups fail; held are the ids of orders
	// another transaction has locked (LockInProgressSince reports them as not found).
	staleListErr, lockErr error
	held                  map[string]bool
	// staleIDs, when set, is what ListInProgressSince returns whatever the orders are (a candidate
	// list that went stale), and lockHook runs at the start of every LockInProgressSince.
	staleIDs []string
	lockHook func(id string)
	// cancelled holds the recorded product order cancels (external id -> time); the err fields make
	// one call fail and lockedIDs lists the external ids locked, in call order.
	cancelled                           map[string]time.Time
	lockExtErr, recordErr, cancelledErr error
	lockedIDs                           []string
	// activations are the activation requests in creation order; the err fields make one call fail.
	activations                                      []domain.Activation
	actCreateErr, actFindErr, actListErr, actSaveErr error
	// actSaveFailAfter, when set, lets that many SaveActivation calls work and fails the later ones.
	actSaveFailAfter, actSaves int
	// actListFailAfter, when set, lets that many ListActivations calls work and fails the later ones.
	actListFailAfter, actLists int
	// compensations are the compensating deactivation records in creation order; the err fields
	// make one call fail.
	compensations                                        []domain.Compensation
	compCreateErr, compFindErr, compSaveErr, compListErr error
	// compLocked counts the FindCompensation calls that took the row lock.
	compLocked int
	// compStaleIDs, when set, is what ListStaleCompensations returns whatever the records are.
	compStaleIDs []string
	// installations are the recorded installation visits by product order; the err fields make one
	// call fail, and instStaleIDs, when set, is what ListAwaitingInstallationSince returns.
	installations                                         map[string]domain.Installation
	instRecordErr, instFoundErr, instLockErr, instMarkErr error
	instListErr, instAwaitLockErr                         error
	instStaleIDs                                          []string
	// instAwaitLockErrID, when set, limits instAwaitLockErr to that order.
	instAwaitLockErrID string
}

func (r *fakeRepo) RecordInstallation(_ context.Context, i domain.Installation) (bool, error) {
	if r.instRecordErr != nil {
		return false, r.instRecordErr
	}
	if _, ok := r.installations[i.OrderID]; ok {
		return false, nil
	}
	if r.installations == nil {
		r.installations = map[string]domain.Installation{}
	}
	r.installations[i.OrderID] = i
	return true, nil
}

func (r *fakeRepo) InstallationRecorded(_ context.Context, id string) (bool, error) {
	_, ok := r.installations[id]
	return ok, r.instFoundErr
}

func (r *fakeRepo) LockOrdersOfProduct(_ context.Context, id string) ([]domain.Order, error) {
	if r.instLockErr != nil {
		return nil, r.instLockErr
	}
	var out []domain.Order
	for _, o := range r.orders {
		if o.ProductOrderID() == id {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *fakeRepo) MarkAwaitingInstallation(_ context.Context, id string, at time.Time) error {
	if r.instMarkErr != nil {
		return r.instMarkErr
	}
	o := r.orders[id]
	o.AwaitingInstallationSince = &at
	r.orders[id] = o
	return nil
}

func (r *fakeRepo) ListAwaitingInstallationSince(_ context.Context, cutoff time.Time, _ int) ([]string, error) {
	if r.instListErr != nil {
		return nil, r.instListErr
	}
	if r.instStaleIDs != nil {
		return r.instStaleIDs, nil
	}
	var ids []string
	for _, o := range r.orders {
		if o.State == domain.StateInProgress && o.AwaitingInstallationSince != nil && o.AwaitingInstallationSince.Before(cutoff) {
			ids = append(ids, o.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (r *fakeRepo) LockAwaitingInstallationSince(_ context.Context, id string, cutoff time.Time) (domain.Order, error) {
	if r.instAwaitLockErr != nil && (r.instAwaitLockErrID == "" || r.instAwaitLockErrID == id) {
		return domain.Order{}, r.instAwaitLockErr
	}
	o, ok := r.orders[id]
	if !ok || r.held[id] || o.State != domain.StateInProgress || o.AwaitingInstallationSince == nil || !o.AwaitingInstallationSince.Before(cutoff) {
		return domain.Order{}, domain.ErrNotFound
	}
	return o, nil
}

func (r *fakeRepo) CreateCompensation(_ context.Context, c domain.Compensation) (bool, error) {
	if r.compCreateErr != nil {
		return false, r.compCreateErr
	}
	for _, e := range r.compensations {
		if e.ExternalID == c.ExternalID {
			return false, nil
		}
	}
	r.compensations = append(r.compensations, c)
	return true, nil
}

func (r *fakeRepo) FindCompensation(_ context.Context, externalID string, forUpdate bool) (domain.Compensation, error) {
	if r.compFindErr != nil {
		return domain.Compensation{}, r.compFindErr
	}
	if forUpdate {
		r.compLocked++
	}
	for _, c := range r.compensations {
		if c.ExternalID == externalID {
			return c, nil
		}
	}
	return domain.Compensation{}, domain.ErrNotFound
}

func (r *fakeRepo) SaveCompensation(_ context.Context, c domain.Compensation) error {
	if r.compSaveErr != nil {
		return r.compSaveErr
	}
	for i := range r.compensations {
		if r.compensations[i].ExternalID == c.ExternalID {
			r.compensations[i] = c
		}
	}
	return nil
}

func (r *fakeRepo) ListStaleCompensations(_ context.Context, cutoff time.Time, _ int) ([]string, error) {
	if r.compListErr != nil {
		return nil, r.compListErr
	}
	if r.compStaleIDs != nil {
		return r.compStaleIDs, nil
	}
	var ids []string
	for _, c := range r.compensations {
		if c.State == domain.CompensationRequested && c.UpdatedAt.Before(cutoff) {
			ids = append(ids, c.ExternalID)
		}
	}
	return ids, nil
}

func (r *fakeRepo) LockExternalID(_ context.Context, id string) error {
	r.lockedIDs = append(r.lockedIDs, id)
	return r.lockExtErr
}

func (r *fakeRepo) RecordProductCancel(_ context.Context, id string, at time.Time) error {
	if r.recordErr != nil {
		return r.recordErr
	}
	if r.cancelled == nil {
		r.cancelled = map[string]time.Time{}
	}
	r.cancelled[id] = at
	return nil
}

func (r *fakeRepo) ProductCancelled(_ context.Context, id string) (bool, error) {
	_, ok := r.cancelled[id]
	return ok, r.cancelledErr
}

func (r *fakeRepo) ListInProgressSince(_ context.Context, cutoff time.Time, limit int) ([]string, error) {
	if r.staleListErr != nil {
		return nil, r.staleListErr
	}
	if r.staleIDs != nil {
		return r.staleIDs, nil
	}
	var ids []string
	for _, o := range r.orders {
		if o.State != domain.StateInProgress || !o.StartedAt.Before(cutoff) {
			continue
		}
		for _, q := range r.requests {
			if q.ServiceOrderID == o.ID && q.State == domain.RequestRequested {
				ids = append(ids, o.ID)
				break
			}
		}
		for _, a := range r.activations {
			if a.ServiceOrderID == o.ID && a.State == domain.ActivationRequested && a.CreatedAt.Before(cutoff) {
				ids = append(ids, o.ID)
				break
			}
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

func (r *fakeRepo) LockInProgressSince(_ context.Context, id string, cutoff time.Time) (domain.Order, error) {
	if r.lockHook != nil {
		r.lockHook(id)
	}
	if r.lockErr != nil {
		return domain.Order{}, r.lockErr
	}
	o, ok := r.orders[id]
	if !ok || r.held[id] || o.State != domain.StateInProgress || !o.StartedAt.Before(cutoff) {
		return domain.Order{}, domain.ErrNotFound
	}
	return o, nil
}

func newRepo() *fakeRepo { return &fakeRepo{orders: map[string]domain.Order{}} }

func (r *fakeRepo) CreateRequests(_ context.Context, reqs []domain.ResourceRequest) error {
	if r.reqCreateErr != nil {
		return r.reqCreateErr
	}
	r.requests = append(r.requests, reqs...)
	return nil
}

func (r *fakeRepo) FindRequest(_ context.Context, externalID string) (domain.ResourceRequest, error) {
	if r.reqFindErr != nil {
		return domain.ResourceRequest{}, r.reqFindErr
	}
	for _, q := range r.requests {
		if q.ExternalID == externalID {
			return q, nil
		}
	}
	return domain.ResourceRequest{}, domain.ErrNotFound
}

func (r *fakeRepo) ListRequests(_ context.Context, serviceOrderID string) ([]domain.ResourceRequest, error) {
	if r.reqListErr != nil {
		return nil, r.reqListErr
	}
	var out []domain.ResourceRequest
	for _, q := range r.requests {
		if q.ServiceOrderID == serviceOrderID {
			out = append(out, q)
		}
	}
	return out, nil
}

func (r *fakeRepo) SaveRequest(_ context.Context, q domain.ResourceRequest) error {
	if r.reqSaveErr != nil {
		return r.reqSaveErr
	}
	for i := range r.requests {
		if r.requests[i].ExternalID == q.ExternalID {
			r.requests[i] = q
		}
	}
	return nil
}

func (r *fakeRepo) CreateActivations(_ context.Context, acts []domain.Activation) error {
	if r.actCreateErr != nil {
		return r.actCreateErr
	}
	r.activations = append(r.activations, acts...)
	return nil
}

func (r *fakeRepo) FindActivation(_ context.Context, externalID string) (domain.Activation, error) {
	if r.actFindErr != nil {
		return domain.Activation{}, r.actFindErr
	}
	for _, a := range r.activations {
		if a.ExternalID == externalID {
			return a, nil
		}
	}
	return domain.Activation{}, domain.ErrNotFound
}

func (r *fakeRepo) ListActivations(_ context.Context, serviceOrderID string) ([]domain.Activation, error) {
	if r.actLists++; r.actListErr != nil {
		return nil, r.actListErr
	}
	if r.actListFailAfter > 0 && r.actLists > r.actListFailAfter {
		return nil, errBoom
	}
	var out []domain.Activation
	for _, a := range r.activations {
		if a.ServiceOrderID == serviceOrderID {
			out = append(out, a)
		}
	}
	return out, nil
}

func (r *fakeRepo) SaveActivation(_ context.Context, a domain.Activation) error {
	if r.actSaveErr != nil {
		return r.actSaveErr
	}
	if r.actSaves++; r.actSaveFailAfter > 0 && r.actSaves > r.actSaveFailAfter {
		return errBoom
	}
	for i := range r.activations {
		if r.activations[i].ExternalID == a.ExternalID {
			r.activations[i] = a
		}
	}
	return nil
}

func (r *fakeRepo) CreateOrder(_ context.Context, o domain.Order) (domain.Order, bool, error) {
	if r.createErr != nil {
		return domain.Order{}, false, r.createErr
	}
	for _, e := range r.orders {
		if e.ExternalID == o.ExternalID {
			return e, false, nil
		}
	}
	r.orders[o.ID] = o
	return o, true, nil
}

func (r *fakeRepo) FindOrder(_ context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error) {
	r.locked = append(r.locked, forUpdate)
	r.findCalls++
	if r.findErrFrom > 0 && r.findCalls >= r.findErrFrom {
		return domain.Order{}, errBoom
	}
	if r.findErr != nil {
		return domain.Order{}, r.findErr
	}
	for _, e := range r.orders {
		if e.ID == ref.ID && ref.ID != "" || e.ExternalID == ref.ExternalID && ref.ExternalID != "" {
			return e, nil
		}
	}
	return domain.Order{}, domain.ErrNotFound
}

func (r *fakeRepo) SaveTransition(_ context.Context, o domain.Order) error {
	if r.saveErr != nil {
		return r.saveErr
	}
	r.orders[o.ID] = o
	return nil
}

func (r *fakeRepo) ListOrders(_ context.Context, f domain.OrderFilter) ([]domain.Order, int64, error) {
	if r.lsErr != nil {
		return nil, 0, r.lsErr
	}
	r.listed = f
	var out []domain.Order
	for _, o := range r.orders {
		if f.OrderID == "" || o.OrderID == f.OrderID {
			out = append(out, o)
		}
	}
	if f.OrderID != "" {
		// the real repository answers newest first
		sort.Slice(out, func(i, j int) bool {
			if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
				return out[i].CreatedAt.After(out[j].CreatedAt)
			}
			return out[i].ID < out[j].ID
		})
		if r.listOldestFirst {
			slices.Reverse(out)
		}
		return out, int64(len(out)), nil
	}
	return out, 7, nil
}

type fakeTM struct{ runs int }

func (m *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	return fn(ctx)
}

type command struct {
	routingKey string
	request    domain.ResourceRequest
	reason     string
	activation domain.Activation
}

type fakePub struct {
	events   []published
	commands []command
	err      error
	// failEvent, when set, is the 1-based number of the only state-changed event that fails with err
	// (every one fails when it is 0).
	failEvent int
	// cmdErr makes the resource commands fail, deactErr only the deactivations.
	cmdErr, deactErr error
	// alerts are the compensation alerts; alertErr makes that publish fail.
	alerts   []domain.Compensation
	alertErr error
}

func (p *fakePub) PublishCompensationAlert(_ context.Context, c domain.Compensation) error {
	if p.alertErr != nil {
		return p.alertErr
	}
	p.alerts = append(p.alerts, c)
	return nil
}

func (p *fakePub) command(key string, r domain.ResourceRequest, reason string) error {
	if p.cmdErr != nil {
		return p.cmdErr
	}
	p.commands = append(p.commands, command{routingKey: key, request: r, reason: reason})
	return nil
}

func (p *fakePub) PublishResourceCreate(_ context.Context, r domain.ResourceRequest) error {
	return p.command(domain.CmdResourceOrderCreate, r, "")
}

func (p *fakePub) PublishResourceCancel(_ context.Context, r domain.ResourceRequest, reason string) error {
	return p.command(domain.CmdResourceOrderCancel, r, reason)
}

func (p *fakePub) PublishActivationCreate(_ context.Context, a domain.Activation) error {
	if p.cmdErr != nil {
		return p.cmdErr
	}
	p.commands = append(p.commands, command{routingKey: domain.CmdServiceActivationCreate, activation: a})
	return nil
}

func (p *fakePub) PublishDeactivationCreate(_ context.Context, a domain.Activation) error {
	if p.cmdErr != nil {
		return p.cmdErr
	}
	if p.deactErr != nil {
		return p.deactErr
	}
	p.commands = append(p.commands, command{routingKey: domain.CmdServiceDeactivationCreate, activation: a})
	return nil
}

func (p *fakePub) PublishStateChanged(_ context.Context, o domain.Order, previous string) error {
	if p.err != nil && (p.failEvent == 0 || p.failEvent == len(p.events)+1) {
		return p.err
	}
	p.events = append(p.events, published{o, previous})
	return nil
}

func setup() (*usecase.Service, *fakeRepo, *fakePub, *fakeTM) {
	repo, pub, tm := newRepo(), &fakePub{}, &fakeTM{}
	return usecase.New(repo, tm, pub, usecase.WithClock(func() time.Time { return t0 })), repo, pub, tm
}

func request() domain.OrderRequest {
	return domain.OrderRequest{
		ExternalID: "ord-1", OrderID: "ord-1",
		Items: []domain.ItemRequest{{ID: "i1.1", SpecificationID: "CFS_HSI"}},
	}
}

func TestCreateOrder_StoresAcknowledgedAndAnnounces(t *testing.T) {
	svc, repo, pub, tm := setup()

	o, created, err := svc.CreateOrder(context.Background(), request())

	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, domain.StateAcknowledged, o.State)
	assert.Equal(t, t0, o.CreatedAt)
	assert.Contains(t, repo.orders, o.ID)
	assert.Equal(t, 1, tm.runs)
	require.Len(t, pub.events, 1)
	assert.Equal(t, published{order: o, previous: ""}, pub.events[0])
}

func TestCreateOrder_RepeatedExternalIDStoresAndAnnouncesNothing(t *testing.T) {
	svc, _, pub, _ := setup()
	first, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)

	again, created, err := svc.CreateOrder(context.Background(), request())

	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, again.ID)
	assert.Len(t, pub.events, 1)
}

func TestCreateOrder_Failures(t *testing.T) {
	t.Run("invalid request", func(t *testing.T) {
		svc, _, _, tm := setup()
		_, _, err := svc.CreateOrder(context.Background(), domain.OrderRequest{})
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
		assert.Zero(t, tm.runs, "nothing is attempted")
	})
	t.Run("store fails", func(t *testing.T) {
		svc, repo, pub, _ := setup()
		repo.createErr = errors.New("db down")
		_, _, err := svc.CreateOrder(context.Background(), request())
		assert.EqualError(t, err, "db down")
		assert.Empty(t, pub.events)
	})
	t.Run("event fails", func(t *testing.T) {
		svc, _, pub, _ := setup()
		pub.err = errors.New("outbox down")
		_, _, err := svc.CreateOrder(context.Background(), request())
		assert.EqualError(t, err, "outbox down")
	})
}

func byID(id string) domain.OrderRef { return domain.OrderRef{ID: id} }

func TestTransition_DrivesTheStateMachineAndAnnouncesEachChange(t *testing.T) {
	svc, repo, pub, _ := setup()
	o, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)

	for _, to := range []string{domain.StateInProgress, domain.StateCompleted} {
		got, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: to})
		require.NoError(t, err)
		assert.Equal(t, to, got.State)
		assert.Equal(t, to, repo.orders[o.ID].State)
	}

	require.Len(t, pub.events, 3)
	assert.Equal(t, "acknowledged", pub.events[1].previous)
	assert.Equal(t, "inProgress", pub.events[2].previous)
	assert.Equal(t, "completed", pub.events[2].order.State)
	assert.NotContains(t, repo.locked, false, "the order is read under its row lock")
}

func TestTransition_ByExternalIDAndWithReason(t *testing.T) {
	svc, _, pub, _ := setup()
	_, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)

	got, err := svc.Transition(context.Background(), domain.TransitionRequest{
		Order: domain.OrderRef{ExternalID: "ord-1"}, To: domain.StateCancelled, Reason: "changed mind"})

	require.NoError(t, err)
	assert.Equal(t, "changed mind", got.CancellationReason)
	assert.Equal(t, "cancelled", pub.events[1].order.State)
}

func TestTransition_SameStateIsIdempotent(t *testing.T) {
	svc, _, pub, _ := setup()
	o, _, _ := svc.CreateOrder(context.Background(), request())
	_, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})
	require.NoError(t, err)

	got, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})

	require.NoError(t, err)
	assert.Equal(t, domain.StateInProgress, got.State)
	assert.Len(t, pub.events, 2, "no second event")
}

func TestTransition_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("invalid request", func(t *testing.T) {
		svc, _, _, tm := setup()
		_, err := svc.Transition(ctx, domain.TransitionRequest{})
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
		assert.Zero(t, tm.runs)
	})
	t.Run("unknown order", func(t *testing.T) {
		svc, _, _, _ := setup()
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ExternalID: "nobody"}, To: domain.StateInProgress})
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("a move the machine forbids", func(t *testing.T) {
		svc, repo, pub, _ := setup()
		o, _, _ := svc.CreateOrder(ctx, request())
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: domain.StateCompleted})
		assert.ErrorIs(t, err, domain.ErrInvalidTransition)
		assert.Equal(t, domain.StateAcknowledged, repo.orders[o.ID].State)
		assert.Len(t, pub.events, 1)
	})
	t.Run("save fails", func(t *testing.T) {
		svc, repo, pub, _ := setup()
		o, _, _ := svc.CreateOrder(ctx, request())
		repo.saveErr = errors.New("db down")
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})
		assert.EqualError(t, err, "db down")
		assert.Len(t, pub.events, 1)
	})
	t.Run("event fails", func(t *testing.T) {
		svc, _, pub, _ := setup()
		o, _, _ := svc.CreateOrder(ctx, request())
		pub.err = errors.New("outbox down")
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})
		assert.EqualError(t, err, "outbox down")
	})
}

func TestReads(t *testing.T) {
	svc, repo, _, _ := setup()
	o, _, _ := svc.CreateOrder(context.Background(), request())

	got, err := svc.GetOrder(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Equal(t, o.ID, got.ID)
	assert.Equal(t, false, repo.locked[len(repo.locked)-1], "a read takes no lock")

	_, err = svc.GetOrder(context.Background(), "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	list, total, err := svc.ListOrders(context.Background(), domain.OrderFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1)
	assert.EqualValues(t, 7, total)

	repo.lsErr = errors.New("db down")
	_, _, err = svc.ListOrders(context.Background(), domain.OrderFilter{})
	assert.EqualError(t, err, "db down")
}
