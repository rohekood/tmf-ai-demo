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

func storedCompensation(t *testing.T, f fixture) (domain.Activation, domain.Compensation) {
	t.Helper()
	_, acts := storedWithActivations(t, f)
	c := domain.NewCompensation(acts[0], t0)
	var inserted bool
	require.NoError(t, f.run(func(ctx context.Context) (err error) {
		inserted, err = f.repo.CreateCompensation(ctx, c)
		return err
	}))
	require.True(t, inserted)
	return acts[0], c
}

func TestCompensations_RoundTripAndCreateIsIdempotent(t *testing.T) {
	f := newFixture(t)
	_, c := storedCompensation(t, f)

	got, err := f.repo.FindCompensation(context.Background(), c.ExternalID, false)
	require.NoError(t, err)
	assert.Equal(t, c, got)

	var again bool
	require.NoError(t, f.run(func(ctx context.Context) (err error) {
		c2 := c
		c2.Attempts = 9
		again, err = f.repo.CreateCompensation(ctx, c2)
		return err
	}))
	assert.False(t, again, "a second create of the same external id inserts nothing")
	got, err = f.repo.FindCompensation(context.Background(), c.ExternalID, false)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Attempts, "and changes nothing")

	require.NoError(t, f.run(func(ctx context.Context) error {
		locked, err := f.repo.FindCompensation(ctx, c.ExternalID, true)
		assert.Equal(t, c, locked)
		return err
	}))

	_, err = f.repo.FindCompensation(context.Background(), "so-1:i1:undo", false)
	assert.ErrorIs(t, err, domain.ErrNotFound, "an id that merely ends :undo is no compensation")
}

func TestSaveCompensation_StoresStateAttemptsAndReason(t *testing.T) {
	f := newFixture(t)
	_, c := storedCompensation(t, f)
	c.State, c.Attempts, c.Reason, c.UpdatedAt = domain.CompensationFailed, 3, "NMS refused", t0.Add(time.Minute)

	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveCompensation(ctx, c) }))

	got, err := f.repo.FindCompensation(context.Background(), c.ExternalID, false)
	require.NoError(t, err)
	assert.Equal(t, c, got)

	c.ExternalID = "nobody:undo"
	err = f.run(func(ctx context.Context) error { return f.repo.SaveCompensation(ctx, c) })
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestListStaleCompensations_OnlyRequestedOnesSentBeforeTheCutoff(t *testing.T) {
	f := newFixture(t)
	_, acts := storedWithActivations(t, f)
	old, fresh := domain.NewCompensation(acts[0], t0), domain.NewCompensation(acts[1], t0.Add(time.Hour))
	require.NoError(t, f.run(func(ctx context.Context) error {
		for _, c := range []domain.Compensation{old, fresh} {
			if _, err := f.repo.CreateCompensation(ctx, c); err != nil {
				return err
			}
		}
		return nil
	}))
	ids, err := f.repo.ListStaleCompensations(context.Background(), t0.Add(time.Minute), 10)
	require.NoError(t, err)
	assert.Equal(t, []string{old.ExternalID}, ids)

	old.State = domain.CompensationCompleted
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveCompensation(ctx, old) }))
	ids, err = f.repo.ListStaleCompensations(context.Background(), t0.Add(2*time.Hour), 1)
	require.NoError(t, err)
	assert.Equal(t, []string{fresh.ExternalID}, ids, "a settled one is not stale; the limit holds")
}

func TestCompensations_TheDatabaseRefusesWhatTheModelForbids(t *testing.T) {
	f := newFixture(t)
	act, c := storedCompensation(t, f)
	for name, mutate := range map[string]func(domain.Compensation) domain.Compensation{
		"a compensation for no activation": func(c domain.Compensation) domain.Compensation {
			c.ExternalID, c.ActivationExternalID = "other:undo", "nobody"
			return c
		},
		"an unknown state": func(c domain.Compensation) domain.Compensation {
			c.ExternalID, c.ActivationExternalID, c.State = "other:undo", act.ExternalID+"x", "weird"
			return c
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := mutate(c)
			assert.Error(t, f.run(func(ctx context.Context) error { _, err := f.repo.CreateCompensation(ctx, bad); return err }))
		})
	}
}

func TestCreateCompensation_ASecondOneForTheSameActivationInsertsNothing(t *testing.T) {
	f := newFixture(t)
	_, c := storedCompensation(t, f)
	other := c
	other.ExternalID = "other:undo"
	var inserted bool
	require.NoError(t, f.run(func(ctx context.Context) (err error) {
		inserted, err = f.repo.CreateCompensation(ctx, other)
		return err
	}))
	assert.False(t, inserted)
	_, err := f.repo.FindCompensation(context.Background(), "other:undo", false)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCompensations_AreAudited(t *testing.T) {
	f := newFixture(t)
	_, c := storedCompensation(t, f)
	c.State = domain.CompensationCompleted
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveCompensation(ctx, c) }))

	var n int64
	require.NoError(t, f.db.Table("audit.logged_actions").Where("table_name = ?", "activation_compensations").Count(&n).Error)
	assert.EqualValues(t, 2, n, "an insert and an update")
}

func TestCompensations_WritesNeedATransactionAndReportFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, c := storedCompensation(t, f)

	_, err := f.repo.CreateCompensation(ctx, c)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, f.repo.SaveCompensation(ctx, c), repository.ErrNoTransaction)

	t.Run("read failures", func(t *testing.T) {
		boom := failOn(f.db, "query", "activation_compensations")
		_, err := f.repo.FindCompensation(ctx, c.ExternalID, false)
		assert.ErrorIs(t, err, boom)
		_, err = f.repo.ListStaleCompensations(ctx, t0, 1)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("create and update failures", func(t *testing.T) {
		boom := failOn(f.db, "create", "activation_compensations")
		err := f.run(func(ctx context.Context) error { _, err := f.repo.CreateCompensation(ctx, c); return err })
		assert.ErrorIs(t, err, boom)
		boom = failOn(f.db, "update", "activation_compensations")
		err = f.run(func(ctx context.Context) error { return f.repo.SaveCompensation(ctx, c) })
		assert.ErrorIs(t, err, boom)
	})
}

// The row lock is what makes a redelivered result, the retry and a second replica take turns on one
// compensation: while a transaction holds it with forUpdate, another forUpdate read waits for the
// commit, and a plain read does not wait.
func TestFindCompensation_ForUpdateWaitsForTheTransactionHoldingTheRow(t *testing.T) {
	f := newFixture(t)
	_, c := storedCompensation(t, f)

	locked := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- f.run(func(ctx context.Context) error {
			if _, err := f.repo.FindCompensation(ctx, c.ExternalID, true); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	select {
	case <-locked:
	case err := <-firstDone:
		t.Fatalf("the first transaction ended before it held the row: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the first transaction did not lock the row")
	}

	_, err := f.repo.FindCompensation(context.Background(), c.ExternalID, false)
	require.NoError(t, err, "a plain read does not wait for the lock")

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- f.run(func(ctx context.Context) error {
			_, err := f.repo.FindCompensation(ctx, c.ExternalID, true)
			return err
		})
	}()
	select {
	case err := <-secondDone:
		close(release)
		t.Fatalf("the second forUpdate read did not wait for the first transaction (err %v)", err)
	case <-time.After(time.Second):
	}

	close(release)
	require.NoError(t, <-firstDone)
	select {
	case err := <-secondDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("the second transaction did not get the row after the first committed")
	}
}
