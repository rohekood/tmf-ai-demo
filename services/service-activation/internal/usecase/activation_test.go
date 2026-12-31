package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
	"tmf/services/service-activation/internal/usecase"
)

var errBoom = errors.New("boom")

// fakeRepo is an in-memory repository; the *Err fields make one call fail.
type fakeRepo struct {
	byID                                         map[string]domain.Activation
	createErr, lockErr, saveErr, getErr, listErr error
	// beforeLock runs at the start of LockActivation: a test makes another replica finish first.
	beforeLock func(id string)

	deactivations                                       map[string]domain.Deactivation
	findActErr, createDeacErr, lockDeacErr, saveDeacErr error
	// beforeLockDeac runs at the start of LockDeactivation.
	beforeLockDeac                   func(id string)
	staleErr, staleDeacErr, deferErr error
}

func (r *fakeRepo) FindActivationByExternalID(_ context.Context, externalID string) (domain.Activation, error) {
	if r.findActErr != nil {
		return domain.Activation{}, r.findActErr
	}
	for _, a := range r.byID {
		if a.ExternalID == externalID {
			return a, nil
		}
	}
	return domain.Activation{}, domain.ErrNotFound
}

func (r *fakeRepo) CreateDeactivation(_ context.Context, d domain.Deactivation) (domain.Deactivation, bool, error) {
	if r.createDeacErr != nil {
		return domain.Deactivation{}, false, r.createDeacErr
	}
	for _, s := range r.deactivations {
		if s.ExternalID == d.ExternalID {
			return s, false, nil
		}
	}
	r.deactivations[d.ID] = d
	return d, true, nil
}

func (r *fakeRepo) LockDeactivation(_ context.Context, id string) (domain.Deactivation, error) {
	if r.beforeLockDeac != nil {
		r.beforeLockDeac(id)
	}
	if r.lockDeacErr != nil {
		return domain.Deactivation{}, r.lockDeacErr
	}
	return r.deactivations[id], nil
}

func (r *fakeRepo) SaveDeactivation(_ context.Context, d domain.Deactivation) error {
	if r.saveDeacErr != nil {
		return r.saveDeacErr
	}
	r.deactivations[d.ID] = d
	return nil
}

func (r *fakeRepo) ClaimStaleActivations(_ context.Context, before, now time.Time, limit int) ([]domain.Activation, error) {
	if r.staleErr != nil {
		return nil, r.staleErr
	}
	var out []domain.Activation
	for _, a := range r.byID {
		if a.State == domain.StateRequested && a.UpdatedAt.Before(before) {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.Before(out[j].UpdatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	for _, a := range out {
		a.UpdatedAt = now
		r.byID[a.ID] = a
	}
	return out, nil
}

func (r *fakeRepo) ClaimStaleDeactivations(_ context.Context, before, now time.Time, limit int) ([]domain.Deactivation, error) {
	if r.staleDeacErr != nil {
		return nil, r.staleDeacErr
	}
	var out []domain.Deactivation
	for _, d := range r.deactivations {
		if d.State == domain.StateRequested && d.UpdatedAt.Before(before) {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.Before(out[j].UpdatedAt) })
	if len(out) > limit {
		out = out[:limit]
	}
	for _, d := range out {
		d.UpdatedAt = now
		r.deactivations[d.ID] = d
	}
	return out, nil
}

func (r *fakeRepo) DeferActivation(_ context.Context, id string, at time.Time) error {
	if r.deferErr != nil {
		return r.deferErr
	}
	if a, ok := r.byID[id]; ok && a.State == domain.StateRequested {
		a.UpdatedAt = at
		r.byID[id] = a
	}
	return nil
}

func (r *fakeRepo) DeferDeactivation(_ context.Context, id string, at time.Time) error {
	if r.deferErr != nil {
		return r.deferErr
	}
	if d, ok := r.deactivations[id]; ok && d.State == domain.StateRequested {
		d.UpdatedAt = at
		r.deactivations[id] = d
	}
	return nil
}

func newRepo() *fakeRepo {
	return &fakeRepo{byID: map[string]domain.Activation{}, deactivations: map[string]domain.Deactivation{}}
}

func (r *fakeRepo) CreateActivation(_ context.Context, a domain.Activation) (domain.Activation, bool, error) {
	if r.createErr != nil {
		return domain.Activation{}, false, r.createErr
	}
	for _, s := range r.byID {
		if s.ExternalID == a.ExternalID {
			return s, false, nil
		}
	}
	r.byID[a.ID] = a
	return a, true, nil
}

func (r *fakeRepo) LockActivation(_ context.Context, id string) (domain.Activation, error) {
	if r.beforeLock != nil {
		r.beforeLock(id)
	}
	if r.lockErr != nil {
		return domain.Activation{}, r.lockErr
	}
	return r.byID[id], nil
}

func (r *fakeRepo) SaveResult(_ context.Context, a domain.Activation) error {
	if r.saveErr != nil {
		return r.saveErr
	}
	r.byID[a.ID] = a
	return nil
}

func (r *fakeRepo) GetActivation(_ context.Context, id string) (domain.Activation, error) {
	return r.byID[id], r.getErr
}

func (r *fakeRepo) ListActivations(_ context.Context, f domain.Filter, offset, limit int) ([]domain.Activation, int, error) {
	if r.listErr != nil {
		return nil, 0, r.listErr
	}
	return []domain.Activation{{ServiceOrderID: f.ServiceOrderID, State: f.State}}, offset + limit, nil
}

type fakeTM struct{ runs int }

func (m *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	return fn(ctx)
}

type fakePub struct {
	published   []domain.Activation
	deactivated []domain.Deactivation
	err         error
}

func (p *fakePub) PublishDeactivationResult(_ context.Context, d domain.Deactivation) error {
	if p.err != nil {
		return p.err
	}
	p.deactivated = append(p.deactivated, d)
	return nil
}

func (p *fakePub) PublishResult(_ context.Context, a domain.Activation) error {
	if p.err != nil {
		return p.err
	}
	p.published = append(p.published, a)
	return nil
}

type fakeNet struct {
	applyRef              string
	applyErr, rollbackErr error
	applied, rolledBack   []string
}

func (n *fakeNet) Apply(_ context.Context, r domain.ActivationRequest) (string, error) {
	n.applied = append(n.applied, r.ExternalID)
	return n.applyRef, n.applyErr
}

func (n *fakeNet) Rollback(_ context.Context, ref string) error {
	n.rolledBack = append(n.rolledBack, ref)
	return n.rollbackErr
}

type fakeTester struct {
	res   ports.TestResult
	err   error
	tests []string
}

func (f *fakeTester) Test(_ context.Context, r domain.ActivationRequest, ref string) (ports.TestResult, error) {
	f.tests = append(f.tests, r.ExternalID+"@"+ref)
	return f.res, f.err
}

type rig struct {
	repo   *fakeRepo
	tm     *fakeTM
	pub    *fakePub
	net    *fakeNet
	tester *fakeTester
	uc     *usecase.Service
}

func newRig() *rig {
	r := &rig{
		repo: newRepo(), tm: &fakeTM{}, pub: &fakePub{}, net: &fakeNet{applyRef: "ref-1"},
		tester: &fakeTester{res: ports.TestResult{Passed: true, Detail: "ok"}},
	}
	r.uc = usecase.New(r.repo, r.tm, r.pub, r.net, r.tester)
	return r
}

func request() domain.ActivationRequest {
	return domain.ActivationRequest{ExternalID: "so-1:1.1", ServiceOrderID: "so-1", ItemID: "1.1", SpecificationID: "RFS_GPON"}
}

func TestActivate_ConfiguresTestsAndAnnouncesTheResult(t *testing.T) {
	r := newRig()

	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, a.State)
	assert.Equal(t, "ref-1", a.ConfigurationRef)
	assert.Equal(t, domain.TestPassed, a.TestResult)
	assert.Equal(t, []string{"so-1:1.1"}, r.net.applied)
	assert.Equal(t, []string{"so-1:1.1@ref-1"}, r.tester.tests, "the test runs on the configuration the network returned")
	assert.Empty(t, r.net.rolledBack)
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, a, r.pub.published[0])
	assert.Equal(t, a, r.repo.byID[a.ID], "the result is stored")
	assert.Equal(t, 2, r.tm.runs, "storing the request and recording the result are two transactions: the network is not called inside one")
}

func TestActivate_ARefusalByTheNetworkIsAFailedResult(t *testing.T) {
	r := newRig()
	r.net.applyErr = joined("no capacity")

	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, a.State)
	assert.Equal(t, "activation rejected by the network: no capacity", a.Reason, "the sentinel's text is not repeated")
	assert.Empty(t, r.tester.tests, "nothing was applied, so nothing is tested")
	assert.Empty(t, r.net.rolledBack)
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, domain.EvtServiceActivationFailed, r.pub.published[0].EventKey())
}

// joined is the shape of the error an adapter returns: the sentinel, wrapped with the network's detail.
func joined(detail string) error { return fmt.Errorf("%w: %s", domain.ErrRejected, detail) }

func TestActivate_AFailedTestRollsBackAndFails(t *testing.T) {
	r := newRig()
	r.tester.res = ports.TestResult{Detail: "no sync"}

	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, a.State)
	assert.Equal(t, "post-activation test failed: no sync", a.Reason)
	assert.Equal(t, domain.TestFailed, a.TestResult)
	assert.Equal(t, "ref-1", a.ConfigurationRef)
	assert.True(t, a.RolledBack)
	assert.Equal(t, []string{"ref-1"}, r.net.rolledBack, "the configuration is taken back")
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, domain.EvtServiceActivationFailed, r.pub.published[0].EventKey())
}

func TestActivate_AFailedRollbackIsRecordedAndStillFails(t *testing.T) {
	r := newRig()
	r.tester.res = ports.TestResult{Detail: "no sync"}
	r.net.rollbackErr = errBoom

	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, a.State)
	assert.False(t, a.RolledBack, "the configuration stays on the network and the result says so")
}

func TestActivate_AnInvalidRequestStoresNothing(t *testing.T) {
	r := newRig()
	_, err := r.uc.Activate(context.Background(), domain.ActivationRequest{})
	assert.ErrorIs(t, err, domain.ErrInvalid)
	assert.Empty(t, r.repo.byID)
	assert.Zero(t, r.tm.runs)
}

func TestActivate_ARedeliveryAfterTheResultChangesAndAnnouncesNothing(t *testing.T) {
	r := newRig()
	first, err := r.uc.Activate(context.Background(), request())
	require.NoError(t, err)

	second, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, first, second)
	assert.Len(t, r.pub.published, 1)
	assert.Len(t, r.net.applied, 1, "the network is not asked again")
	assert.Len(t, r.tester.tests, 1)
}

func TestActivate_AnUnansweredCommandIsRetriedFromTheRequestedActivation(t *testing.T) {
	r := newRig()
	r.net.applyErr = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	require.ErrorIs(t, err, errBoom, "the network could not be asked: the command is retried")
	require.Len(t, r.repo.byID, 1)
	for _, a := range r.repo.byID {
		assert.Equal(t, domain.StateRequested, a.State, "nothing final is recorded")
	}
	assert.Empty(t, r.pub.published)

	r.net.applyErr = nil // the network is back: the redelivery finishes what the first delivery stored
	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, a.State)
	assert.Len(t, r.repo.byID, 1, "one activation per external id")
	assert.Len(t, r.pub.published, 1)
}

func TestActivate_ATestThatCannotRunIsRetried(t *testing.T) {
	r := newRig()
	r.tester.err = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	assert.ErrorIs(t, err, errBoom)
	assert.Empty(t, r.pub.published)
	assert.Empty(t, r.net.rolledBack, "an unknown test outcome does not take the configuration back")
}

func TestActivate_AReplicaThatFinishesSecondAnnouncesNothing(t *testing.T) {
	r := newRig()
	// Another replica applied the same command and recorded its result between this one's test and
	// its own recording.
	r.repo.beforeLock = func(id string) {
		a := r.repo.byID[id]
		a.Complete("ref-other", "other replica", time.Now())
		r.repo.byID[id] = a
		r.repo.beforeLock = nil
	}

	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, "ref-other", a.ConfigurationRef, "the recorded result wins")
	assert.Empty(t, r.pub.published, "and was announced by the replica that recorded it")
	assert.Equal(t, []string{"ref-1"}, r.net.rolledBack, "a configuration the recorded result does not keep is taken back")
}

// The rollback-versus-second-apply race of ports.Network: one replica fails the test and rolls the
// configuration back while another is still applying, which re-creates it under the same reference.
func TestActivate_ASecondApplyThatOutlivesARollbackIsTakenBackAgain(t *testing.T) {
	r := newRig()
	r.repo.beforeLock = func(id string) {
		a := r.repo.byID[id]
		a.FailTest("ref-1", "no sync", true, time.Now())
		r.repo.byID[id] = a
		r.repo.beforeLock = nil
	}

	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, a.State)
	assert.Empty(t, r.pub.published)
	assert.Equal(t, []string{"ref-1"}, r.net.rolledBack, "the configuration this replica applied is rolled back again, idempotently")
}

func TestActivate_AReplicaThatAppliedTheSameConfigurationKeepsIt(t *testing.T) {
	r := newRig()
	r.repo.beforeLock = func(id string) {
		a := r.repo.byID[id]
		a.Complete("ref-1", "other replica", time.Now())
		r.repo.byID[id] = a
		r.repo.beforeLock = nil
	}

	_, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Empty(t, r.net.rolledBack, "the recorded result keeps the configuration")
}

func TestActivate_AReplicaThatAppliedNothingTakesNothingBack(t *testing.T) {
	r := newRig()
	r.net.applyErr = joined("no capacity")
	r.repo.beforeLock = func(id string) {
		a := r.repo.byID[id]
		a.FailRejected("no capacity", time.Now())
		r.repo.byID[id] = a
		r.repo.beforeLock = nil
	}

	_, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Empty(t, r.net.rolledBack)
}

func TestActivate_StorageFailures(t *testing.T) {
	for name, set := range map[string]func(*rig){
		"storing the request":   func(r *rig) { r.repo.createErr = errBoom },
		"locking the result":    func(r *rig) { r.repo.lockErr = errBoom },
		"saving the result":     func(r *rig) { r.repo.saveErr = errBoom },
		"announcing the result": func(r *rig) { r.pub.err = errBoom },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig()
			set(r)
			_, err := r.uc.Activate(context.Background(), request())
			assert.ErrorIs(t, err, errBoom)
		})
	}
}

func TestReads(t *testing.T) {
	r := newRig()
	r.repo.byID["a1"] = domain.Activation{ID: "a1"}
	a, err := r.uc.GetActivation(context.Background(), "a1")
	require.NoError(t, err)
	assert.Equal(t, "a1", a.ID)
	r.repo.getErr = errBoom
	_, err = r.uc.GetActivation(context.Background(), "a1")
	assert.ErrorIs(t, err, errBoom)

	list, total, err := r.uc.ListActivations(context.Background(), domain.Filter{State: "failed"}, 5, 10)
	require.NoError(t, err)
	assert.Equal(t, 15, total)
	assert.Equal(t, "failed", list[0].State)
	r.repo.listErr = errBoom
	_, _, err = r.uc.ListActivations(context.Background(), domain.Filter{}, 0, 1)
	assert.ErrorIs(t, err, errBoom)
}
