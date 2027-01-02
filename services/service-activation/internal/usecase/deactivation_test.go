package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/core/domain"
)

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

func deactivation() domain.DeactivationRequest {
	return domain.DeactivationRequest{
		ExternalID: "term-1:1.2", ServiceOrderID: "term-1", ItemID: "1.2", SagaID: "s",
		ActivationExternalID: "so-1:1.1", SpecificationID: "RFS_GPON",
	}
}

// activated stores the completed activation of "so-1:1.1" the deactivation targets.
func (r *rig) activated(t *testing.T) {
	t.Helper()
	a, err := r.uc.Activate(context.Background(), request())
	require.NoError(t, err)
	require.Equal(t, domain.StateCompleted, a.State)
	r.net.rolledBack, r.pub.published = nil, nil
}

func TestDeactivate_TakesTheConfigurationBackAndAnnouncesIt(t *testing.T) {
	r := newRig()
	r.activated(t)

	d, err := r.uc.Deactivate(context.Background(), deactivation())

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, d.State)
	assert.Equal(t, "ref-1", d.ConfigurationRef)
	assert.Equal(t, []string{"ref-1"}, r.net.rolledBack, "the network takes back the reference the activation recorded")
	require.Len(t, r.pub.deactivated, 1)
	assert.Equal(t, domain.EvtServiceDeactivationCompleted, r.pub.deactivated[0].EventKey())
	assert.Equal(t, d, r.repo.deactivations[d.ID])

	// A redelivery changes nothing and asks the network nothing, but announces the same result
	// again: the caller sends the command again because its copy of the event was lost.
	again, err := r.uc.Deactivate(context.Background(), deactivation())
	require.NoError(t, err)
	assert.Equal(t, d.ID, again.ID)
	assert.Len(t, r.net.rolledBack, 1)
	require.Len(t, r.pub.deactivated, 2)
	assert.Equal(t, d, r.pub.deactivated[1])
	assert.Equal(t, d, r.repo.deactivations[d.ID], "the stored result is unchanged")
}

func TestDeactivate_ARedeliveryOfAFailedResultAnnouncesTheFailureAgain(t *testing.T) {
	r := newRig()
	first, err := r.uc.Deactivate(context.Background(), deactivation()) // no activation: failed
	require.NoError(t, err)
	require.Equal(t, domain.StateFailed, first.State)

	again, err := r.uc.Deactivate(context.Background(), deactivation())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, again.State)
	require.Len(t, r.pub.deactivated, 2)
	assert.Equal(t, domain.EvtServiceDeactivationFailed, r.pub.deactivated[1].EventKey())
}

func TestDeactivate_AnnouncingAgainFailsTheRedelivery(t *testing.T) {
	r := newRig()
	r.activated(t)
	_, err := r.uc.Deactivate(context.Background(), deactivation())
	require.NoError(t, err)
	r.pub.err = errBoom

	_, err = r.uc.Deactivate(context.Background(), deactivation())

	assert.ErrorIs(t, err, errBoom, "the command is redelivered until the event is queued")
}

func TestDeactivate_NothingToTakeDownIsAFailedResult(t *testing.T) {
	t.Run("no such activation", func(t *testing.T) {
		r := newRig()

		d, err := r.uc.Deactivate(context.Background(), deactivation())

		require.NoError(t, err)
		assert.Equal(t, domain.StateFailed, d.State)
		assert.Equal(t, "no activation so-1:1.1 to take down", d.Reason)
		assert.Empty(t, r.net.rolledBack)
		assert.Equal(t, domain.EvtServiceDeactivationFailed, r.pub.deactivated[0].EventKey())
	})
	t.Run("the activation did not complete", func(t *testing.T) {
		r := newRig()
		r.net.applyErr = joined("no capacity")
		_, err := r.uc.Activate(context.Background(), request())
		require.NoError(t, err)

		d, err := r.uc.Deactivate(context.Background(), deactivation())

		require.NoError(t, err)
		assert.Equal(t, domain.StateFailed, d.State)
		assert.Equal(t, "activation so-1:1.1 is failed: no configuration to take down", d.Reason)
		assert.Empty(t, r.net.rolledBack)
	})
}

func TestDeactivate_ARefusalByTheNetworkIsAFailedResultAndAnyOtherErrorIsRetried(t *testing.T) {
	r := newRig()
	r.activated(t)
	r.net.rollbackErr = joined("line busy")

	d, err := r.uc.Deactivate(context.Background(), deactivation())

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, d.State)
	assert.Equal(t, "deactivation rejected by the network: line busy", d.Reason)

	retry := newRig()
	retry.activated(t)
	retry.net.rollbackErr = errBoom
	_, err = retry.uc.Deactivate(context.Background(), deactivation())
	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, domain.StateRequested, retry.repo.deactivations[firstKey(retry.repo.deactivations)].State, "retried from the requested deactivation")
	retry.net.rollbackErr = nil
	d, err = retry.uc.Deactivate(context.Background(), deactivation())
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, d.State)
}

func firstKey(m map[string]domain.Deactivation) string {
	for k := range m {
		return k
	}
	return ""
}

func TestDeactivate_AnInvalidRequestStoresNothing(t *testing.T) {
	r := newRig()
	bad := deactivation()
	bad.ActivationExternalID = ""

	_, err := r.uc.Deactivate(context.Background(), bad)

	assert.ErrorIs(t, err, domain.ErrInvalid)
	assert.Empty(t, r.repo.deactivations)
}

func TestDeactivate_AReplicaThatFinishesSecondAnnouncesNothing(t *testing.T) {
	r := newRig()
	r.activated(t)
	r.repo.beforeLockDeac = func(id string) {
		d := r.repo.deactivations[id]
		d.Complete("ref-other", t0)
		r.repo.deactivations[id] = d
	}

	d, err := r.uc.Deactivate(context.Background(), deactivation())

	require.NoError(t, err)
	assert.Equal(t, "ref-other", d.ConfigurationRef, "the recorded result wins")
	assert.Empty(t, r.pub.deactivated)
}

func TestDeactivate_Failures(t *testing.T) {
	for name, set := range map[string]func(*rig){
		"storing the request":    func(r *rig) { r.repo.createDeacErr = errBoom },
		"finding the activation": func(r *rig) { r.repo.findActErr = errBoom },
		"locking the result":     func(r *rig) { r.repo.lockDeacErr = errBoom },
		"saving the result":      func(r *rig) { r.repo.saveDeacErr = errBoom },
		"announcing the result":  func(r *rig) { r.pub.err = errBoom },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig()
			r.activated(t)
			set(r)
			_, err := r.uc.Deactivate(context.Background(), deactivation())
			assert.ErrorIs(t, err, errBoom)
		})
	}
}
