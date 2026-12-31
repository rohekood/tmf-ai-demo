package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/core/domain"
)

const budget = time.Hour

// clocked gives the rig a retry budget and a clock the test moves.
func clocked(r *rig) *time.Time {
	now := t0
	r.uc.WithRetryBudget(budget).SetClock(func() time.Time { return now })
	return &now
}

func TestActivate_AnUnreachableNetworkIsRetriedUntilTheBudgetIsUsedUp(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.net.applyErr = errBoom

	_, err := r.uc.Activate(context.Background(), request())
	require.ErrorIs(t, err, errBoom, "inside the budget the command is retried")
	assert.Empty(t, r.pub.published)

	*now = t0.Add(budget - time.Second)
	_, err = r.uc.Activate(context.Background(), request())
	require.ErrorIs(t, err, errBoom)

	*now = t0.Add(budget)
	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err, "past the budget the activation fails instead of being retried again")
	assert.Equal(t, domain.StateFailed, a.State)
	assert.Equal(t, "network unavailable, gave up retrying: boom", a.Reason)
	assert.Empty(t, a.ConfigurationRef)
	assert.Empty(t, r.net.rolledBack, "nothing was applied, so nothing is taken back")
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, domain.EvtServiceActivationFailed, r.pub.published[0].EventKey())
}

func TestActivate_ATestThatNeverRunsFailsAfterTheBudgetAndTakesTheConfigurationBack(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.tester.err = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	require.ErrorIs(t, err, errBoom)

	*now = t0.Add(2 * budget)
	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, a.State)
	assert.Equal(t, "ref-1", a.ConfigurationRef)
	assert.True(t, a.RolledBack)
	assert.Equal(t, []string{"ref-1"}, r.net.rolledBack)
	assert.Empty(t, a.TestResult, "the test never ran")
}

func TestActivate_AFailedRollbackWhenGivingUpIsRecorded(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.tester.err = errBoom
	r.net.rollbackErr = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	require.Error(t, err)

	*now = t0.Add(budget)
	a, err := r.uc.Activate(context.Background(), request())

	require.NoError(t, err)
	assert.False(t, a.RolledBack, "the configuration stays on the network and the result says so")
}

func TestActivate_WithoutABudgetTheCommandIsRetriedForEver(t *testing.T) {
	r := newRig()
	now := t0
	r.uc.SetClock(func() time.Time { return now })
	r.net.applyErr = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	require.Error(t, err)

	now = t0.Add(1000 * time.Hour)
	_, err = r.uc.Activate(context.Background(), request())
	assert.ErrorIs(t, err, errBoom)
}

func TestDeactivate_AnUnreachableNetworkFailsTheDeactivationAfterTheBudget(t *testing.T) {
	r := newRig()
	r.activated(t)
	now := clocked(r)
	r.net.rollbackErr = errBoom

	_, err := r.uc.Deactivate(context.Background(), deactivation())
	require.ErrorIs(t, err, errBoom, "inside the budget the command is retried")

	*now = t0.Add(budget)
	d, err := r.uc.Deactivate(context.Background(), deactivation())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, d.State)
	assert.Equal(t, "network unavailable, gave up retrying: boom", d.Reason)
	require.Len(t, r.pub.deactivated, 1)
	assert.Equal(t, domain.EvtServiceDeactivationFailed, r.pub.deactivated[0].EventKey())
}

func TestResume_FinishesCommandsTheConsumerGaveUpOn(t *testing.T) {
	r := newRig()
	r.activated(t) // the configuration the deactivation takes back
	now := clocked(r)
	second := request()
	second.ExternalID = "so-2:1.1"
	r.net.applyErr, r.net.rollbackErr = errBoom, errBoom
	_, err := r.uc.Activate(context.Background(), second)
	require.Error(t, err, "the consumer's retries are over: the command is dead-lettered, the activation stays requested")
	_, err = r.uc.Deactivate(context.Background(), deactivation())
	require.Error(t, err)
	r.net.applyErr, r.net.rollbackErr = nil, nil

	*now = t0.Add(time.Minute)
	n, err := r.uc.Resume(context.Background(), t0.Add(30*time.Second), 10)

	require.NoError(t, err)
	assert.Equal(t, 2, n, "the network is back: both finish")
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, "so-2:1.1", r.pub.published[0].ExternalID)
	require.Len(t, r.pub.deactivated, 1)
	assert.Equal(t, domain.StateCompleted, r.pub.deactivated[0].State)

	n, err = r.uc.Resume(context.Background(), t0.Add(time.Hour), 10)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing is left requested")
}

func TestResume_AnItemThatFailsAgainIsLeftForTheNextRunUntilTheBudgetEnds(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.net.applyErr = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	require.Error(t, err)

	*now = t0.Add(time.Minute)
	n, err := r.uc.Resume(context.Background(), *now, 10)
	require.NoError(t, err, "a failing item does not fail the run")
	assert.Zero(t, n)
	assert.Empty(t, r.pub.published)

	*now = t0.Add(budget)
	n, err = r.uc.Resume(context.Background(), *now, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, domain.StateFailed, r.pub.published[0].State)
	assert.Contains(t, r.pub.published[0].Reason, "gave up retrying")
}

func TestResume_ADeactivationThatFailsAgainIsLeftForTheNextRun(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.activated(t)
	r.net.rollbackErr = errBoom
	_, err := r.uc.Deactivate(context.Background(), deactivation())
	require.Error(t, err)

	*now = t0.Add(time.Minute)
	n, err := r.uc.Resume(context.Background(), *now, 10)

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, r.pub.deactivated)
}

func TestResume_ReportsAFailureToList(t *testing.T) {
	r := newRig()
	r.repo.staleErr = errBoom
	_, err := r.uc.Resume(context.Background(), t0, 1)
	assert.ErrorIs(t, err, errBoom)

	r.repo.staleErr, r.repo.staleDeacErr = nil, errBoom
	_, err = r.uc.Resume(context.Background(), t0, 1)
	assert.ErrorIs(t, err, errBoom)
}

func TestResume_AFailingOldCommandDoesNotBlockANewerOneOnTheNextRun(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.net.applyErr = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	require.Error(t, err)
	*now = t0.Add(10 * time.Second)
	newer := request()
	newer.ExternalID = "so-2:1.1"
	_, err = r.uc.Activate(context.Background(), newer)
	require.Error(t, err)

	*now = t0.Add(time.Minute)
	n, err := r.uc.Resume(context.Background(), now.Add(-30*time.Second), 1)
	require.NoError(t, err)
	assert.Zero(t, n, "the oldest command fails again")

	r.net.applyErr = nil
	*now = t0.Add(time.Minute + 10*time.Second)
	n, err = r.uc.Resume(context.Background(), now.Add(-30*time.Second), 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the failing head was backed off, so the newer command gets its turn")
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, "so-2:1.1", r.pub.published[0].ExternalID)
}

func TestResume_ABackedOffCommandStillFailsWhenTheBudgetFromItsCreationEnds(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.net.applyErr = errBoom
	_, err := r.uc.Activate(context.Background(), request())
	require.Error(t, err)

	for _, at := range []time.Duration{10 * time.Minute, 30 * time.Minute, 50 * time.Minute} {
		*now = t0.Add(at)
		n, err := r.uc.Resume(context.Background(), now.Add(-5*time.Minute), 10)
		require.NoError(t, err)
		assert.Zero(t, n, "inside the budget: backed off, not failed")
	}

	*now = t0.Add(budget)
	n, err := r.uc.Resume(context.Background(), now.Add(-5*time.Minute), 10)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the budget counts from the creation, not from the last attempt")
	require.Len(t, r.pub.published, 1)
	assert.Equal(t, domain.StateFailed, r.pub.published[0].State)
}

func TestResume_ABackedOffDeactivationIsNotPickedUpAgainAtOnce(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.activated(t)
	r.net.rollbackErr = errBoom
	_, err := r.uc.Deactivate(context.Background(), deactivation())
	require.Error(t, err)

	*now = t0.Add(time.Minute)
	before := now.Add(-30 * time.Second)
	_, err = r.uc.Resume(context.Background(), before, 10)
	require.NoError(t, err)
	r.net.rolledBack = nil

	_, err = r.uc.Resume(context.Background(), before, 10)
	require.NoError(t, err)
	assert.Empty(t, r.net.rolledBack, "the failed attempt moved the deactivation out of the stale window")
}

func TestResume_ABackOffThatCannotBeRecordedIsOnlyLogged(t *testing.T) {
	r := newRig()
	now := clocked(r)
	r.activated(t)
	r.net.applyErr, r.net.rollbackErr = errBoom, errBoom
	second := request()
	second.ExternalID = "so-2:1.1"
	_, err := r.uc.Activate(context.Background(), second)
	require.Error(t, err)
	_, err = r.uc.Deactivate(context.Background(), deactivation())
	require.Error(t, err)
	r.repo.deferErr = errBoom

	*now = t0.Add(time.Minute)
	n, err := r.uc.Resume(context.Background(), *now, 10)

	require.NoError(t, err)
	assert.Zero(t, n)
}
