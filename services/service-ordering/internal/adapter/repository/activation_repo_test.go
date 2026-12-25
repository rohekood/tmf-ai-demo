package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

// storedWithActivations stores a two-RFS order and the activations that PlanActivations makes of it.
func storedWithActivations(t *testing.T, f fixture) (domain.Order, []domain.Activation) {
	t.Helper()
	r := request("ext-1")
	r.Items = append(r.Items, domain.ItemRequest{ID: "i1.3", SpecificationID: "RFS_GPON"})
	o, _ := create(t, f.repo, f.run, domain.NewOrder(r, t0))
	acts := domain.PlanActivations(o, t0)
	require.Len(t, acts, 2)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.CreateActivations(ctx, acts) }))
	// The characteristics are sent with the command and not stored.
	for i := range acts {
		acts[i].Characteristics = nil
	}
	return o, acts
}

func TestActivations_RoundTripInItemOrder(t *testing.T) {
	f := newFixture(t)
	o, acts := storedWithActivations(t, f)

	got, err := f.repo.ListActivations(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Equal(t, acts, got)

	one, err := f.repo.FindActivation(context.Background(), acts[1].ExternalID)
	require.NoError(t, err)
	assert.Equal(t, acts[1], one)

	_, err = f.repo.FindActivation(context.Background(), "nobody")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	none, err := f.repo.ListActivations(context.Background(), "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11")
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestSaveActivation_StoresStateAndReason(t *testing.T) {
	f := newFixture(t)
	_, acts := storedWithActivations(t, f)
	acts[0].State, acts[0].Reason, acts[0].UpdatedAt = domain.ActivationFailed, "no sync", t0.Add(time.Minute)

	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveActivation(ctx, acts[0]) }))

	got, err := f.repo.FindActivation(context.Background(), acts[0].ExternalID)
	require.NoError(t, err)
	assert.Equal(t, acts[0], got)

	missing := acts[0]
	missing.ExternalID = "nobody"
	err = f.run(func(ctx context.Context) error { return f.repo.SaveActivation(ctx, missing) })
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestActivations_TheDatabaseRefusesWhatTheModelForbids(t *testing.T) {
	f := newFixture(t)
	o, acts := storedWithActivations(t, f)
	for name, mutate := range map[string]func(domain.Activation) domain.Activation{
		"a second activation for an item": func(a domain.Activation) domain.Activation { a.ExternalID = "other"; return a },
		"an activation for no item": func(a domain.Activation) domain.Activation {
			a.ExternalID, a.ItemID = "other", "i9.9"
			return a
		},
		"an unknown state": func(a domain.Activation) domain.Activation {
			a.ExternalID, a.ItemID, a.State = "other", "i1.1", "weird"
			return a
		},
		"the same external id": func(a domain.Activation) domain.Activation { a.ItemID = "i1.1"; return a },
	} {
		t.Run(name, func(t *testing.T) {
			bad := mutate(acts[0])
			assert.Error(t, f.run(func(ctx context.Context) error { return f.repo.CreateActivations(ctx, []domain.Activation{bad}) }))
		})
	}
	got, err := f.repo.ListActivations(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Len(t, got, 2)
}

func TestActivations_AreAudited(t *testing.T) {
	f := newFixture(t)
	_, acts := storedWithActivations(t, f)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveActivation(ctx, acts[0]) }))

	var n int64
	require.NoError(t, f.db.Table("audit.logged_actions").Where("table_name = ?", "activation_requests").Count(&n).Error)
	assert.EqualValues(t, 3, n, "two inserts and an update")
}

func TestActivations_WritesNeedATransactionAndReportFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, acts := storedWithActivations(t, f)

	assert.ErrorIs(t, f.repo.CreateActivations(ctx, acts), repository.ErrNoTransaction)
	assert.ErrorIs(t, f.repo.SaveActivation(ctx, acts[0]), repository.ErrNoTransaction)

	t.Run("read failures", func(t *testing.T) {
		boom := failOn(f.db, "query", "activation_requests")
		_, err := f.repo.FindActivation(ctx, acts[0].ExternalID)
		assert.ErrorIs(t, err, boom)
		_, err = f.repo.ListActivations(ctx, acts[0].ServiceOrderID)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("update failure", func(t *testing.T) {
		boom := failOn(f.db, "update", "activation_requests")
		err := f.run(func(ctx context.Context) error { return f.repo.SaveActivation(ctx, acts[0]) })
		assert.ErrorIs(t, err, boom)
	})
}

func TestListInProgressSince_AnOrderWaitingForAnActivationIsCandidateFromTheActivationsAge(t *testing.T) {
	f := newFixture(t)
	// Allocated long ago (started 3h before t0), activation requested at t0.
	o := startedOrder(t, f, "act", t0.Add(-3*time.Hour))
	reqs, err := f.repo.ListRequests(context.Background(), o.ID)
	require.NoError(t, err)
	reqs[0].State = domain.RequestCompleted
	acts := domain.PlanActivations(o, t0)
	require.NoError(t, f.run(func(ctx context.Context) error {
		if err := f.repo.SaveRequest(ctx, reqs[0]); err != nil {
			return err
		}
		return f.repo.CreateActivations(ctx, acts)
	}))

	ids, err := f.repo.ListInProgressSince(context.Background(), t0, 10)
	require.NoError(t, err)
	assert.Empty(t, ids, "the order is old but its activation is not")

	ids, err = f.repo.ListInProgressSince(context.Background(), t0.Add(time.Second), 10)
	require.NoError(t, err)
	assert.Equal(t, []string{o.ID}, ids)

	acts[0].State = domain.ActivationCompleted
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveActivation(ctx, acts[0]) }))
	ids, err = f.repo.ListInProgressSince(context.Background(), t0.Add(time.Second), 10)
	require.NoError(t, err)
	assert.Empty(t, ids, "nothing waits any more")
}
