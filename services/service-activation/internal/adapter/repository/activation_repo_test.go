package repository_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-activation/internal/adapter/repository"
	"tmf/services/service-activation/internal/core/domain"
)

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func testID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func newActivation(n int, serviceOrder string) domain.Activation {
	return domain.New(testID(n), domain.ActivationRequest{
		ExternalID: fmt.Sprintf("%s:%d", serviceOrder, n), ServiceOrderID: serviceOrder, ItemID: fmt.Sprint(n), SagaID: "saga",
		SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification",
		Characteristics: []domain.Characteristic{{Name: "vlan", Value: "100"}},
	}, t0.Add(time.Duration(n)*time.Second))
}

func TestCreateActivation_StoresOncePerExternalID(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a := newActivation(1, "so-1")

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		stored, inserted, err := repo.CreateActivation(ctx, a)
		require.NoError(t, err)
		assert.True(t, inserted)
		assert.Equal(t, a, stored)
		return nil
	}))

	dup := newActivation(2, "so-1")
	dup.ExternalID = a.ExternalID
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		stored, inserted, err := repo.CreateActivation(ctx, dup)
		require.NoError(t, err)
		assert.False(t, inserted, "the external id has an activation already")
		assert.Equal(t, a.ID, stored.ID, "the stored one is returned, not the new id")
		return nil
	}))
	_, err := repo.GetActivation(context.Background(), dup.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestActivation_RoundTripsEveryFieldAndTheResult(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a := newActivation(1, "so-1")
	a.Characteristics = nil
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateActivation(ctx, a); return err }))

	got, err := repo.GetActivation(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Characteristics, "no characteristics are stored as an empty array")
	assert.Equal(t, domain.StateRequested, got.State)
	assert.Nil(t, got.CompletedAt)

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		locked, err := repo.LockActivation(ctx, a.ID)
		require.NoError(t, err)
		locked.FailTest("ref-1", "no sync", true, t0.Add(time.Hour))
		return repo.SaveResult(ctx, locked)
	}))

	got, err = repo.GetActivation(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "post-activation test failed: no sync", got.Reason)
	assert.Equal(t, "ref-1", got.ConfigurationRef)
	assert.Equal(t, domain.TestFailed, got.TestResult)
	assert.Equal(t, "no sync", got.TestDetail)
	assert.True(t, got.RolledBack)
	require.NotNil(t, got.CompletedAt)
	assert.True(t, got.CompletedAt.Equal(t0.Add(time.Hour)))
	assert.Equal(t, "so-1", got.ServiceOrderID)
	assert.Equal(t, "saga", got.SagaID)
	assert.Equal(t, "ResourceFacingServiceSpecification", got.SpecificationType)
}

func TestActivation_CharacteristicsRoundTrip(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a := newActivation(1, "so-1")
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateActivation(ctx, a); return err }))
	got, err := repo.GetActivation(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.Characteristics, got.Characteristics)
}

func TestLockActivation_NotFound(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.LockActivation(ctx, testID(9))
		assert.ErrorIs(t, err, domain.ErrNotFound)
		return nil
	}))
}

func TestWritesNeedATransaction(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	ctx := context.Background()
	_, _, err := repo.CreateActivation(ctx, newActivation(1, "so"))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = repo.LockActivation(ctx, testID(1))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.SaveResult(ctx, newActivation(1, "so")), repository.ErrNoTransaction)
}

func TestListActivations_FiltersPagesAndCounts(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		for n, so := range []string{"so-a", "so-a", "so-b"} {
			if _, _, err := repo.CreateActivation(ctx, newActivation(n+1, so)); err != nil {
				return err
			}
		}
		done := newActivation(1, "so-a")
		done.Complete("ref", "ok", t0.Add(time.Hour))
		return repo.SaveResult(ctx, done)
	}))
	ctx := context.Background()

	all, total, err := repo.ListActivations(ctx, domain.Filter{}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	require.Len(t, all, 3)
	assert.Equal(t, testID(3), all[0].ID, "newest first")

	page, total, err := repo.ListActivations(ctx, domain.Filter{}, 1, 1)
	require.NoError(t, err)
	assert.Equal(t, 3, total, "the total ignores paging")
	require.Len(t, page, 1)
	assert.Equal(t, testID(2), page[0].ID)

	byOrder, total, err := repo.ListActivations(ctx, domain.Filter{ServiceOrderID: "so-a"}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	assert.Len(t, byOrder, 2)

	byState, total, err := repo.ListActivations(ctx, domain.Filter{State: domain.StateCompleted}, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Equal(t, testID(1), byState[0].ID)

	both, total, err := repo.ListActivations(ctx, domain.Filter{ServiceOrderID: "so-b", State: domain.StateCompleted}, 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, both)
}

func TestWritesAreAuditedWithTheActingUser(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repository.NewTransactionManager(db).Run(ctx, func(ctx context.Context) error {
		_, _, err := repo.CreateActivation(ctx, newActivation(1, "so"))
		return err
	}))
	require.NoError(t, run(t, db, func(ctx context.Context) error { // no user: the system user
		a := newActivation(1, "so")
		a.Complete("r", "d", t0)
		return repo.SaveResult(ctx, a)
	}))
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'activations' ORDER BY action_tstamp_clk`).Scan(&users).Error)
	assert.Equal(t, []string{"alice", string(repository.SystemUser)}, users)
}

func TestReadsFailOnAClosedDatabase(t *testing.T) {
	for name, call := range map[string]func(*repository.Repo, context.Context) error{
		"get": func(r *repository.Repo, ctx context.Context) error {
			_, err := r.GetActivation(ctx, testID(1))
			return err
		},
		"list": func(r *repository.Repo, ctx context.Context) error {
			_, _, err := r.ListActivations(ctx, domain.Filter{}, 0, 1)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := newDB(t)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			require.NoError(t, sqlDB.Close())
			assert.Error(t, call(repository.NewRepo(db), context.Background()))
		})
	}
}

func TestWritesFailWhenTheStatementFails(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a := newActivation(1, "so")
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateActivation(ctx, a); return err }))

	// A table that is not there, inside an open transaction: every statement fails.
	break1 := func(ctx context.Context, fn func(context.Context) error) error {
		return repository.NewTransactionManager(db).Run(ctx, func(ctx context.Context) error {
			tx, _ := repository.WriteTx(ctx)
			require.NoError(t, tx.Exec("ALTER TABLE activations RENAME TO activations_gone").Error)
			return fn(ctx)
		})
	}
	for name, fn := range map[string]func(context.Context) error{
		"create": func(ctx context.Context) error {
			_, _, err := repo.CreateActivation(ctx, newActivation(2, "so"))
			return err
		},
		"lock": func(ctx context.Context) error { _, err := repo.LockActivation(ctx, a.ID); return err },
		"save": func(ctx context.Context) error { return repo.SaveResult(ctx, a) },
	} {
		t.Run(name, func(t *testing.T) { assert.Error(t, break1(context.Background(), fn)) })
	}
}

func TestReadAfterConflictFailsWhenTheRowVanished(t *testing.T) {
	// The conflicting row is read in the same transaction; a failure of that read is reported.
	db := newDB(t)
	repo := repository.NewRepo(db)
	a := newActivation(1, "so")
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateActivation(ctx, a); return err }))
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-read", func(tx *gorm.DB) {
		_ = tx.AddError(fmt.Errorf("read refused"))
	}))
	err := run(t, db, func(ctx context.Context) error {
		dup := newActivation(2, "so")
		dup.ExternalID = a.ExternalID
		_, _, err := repo.CreateActivation(ctx, dup)
		return err
	})
	assert.ErrorContains(t, err, "db read activation failed")
}

func TestListActivations_ReportsAFailedPageQuery(t *testing.T) {
	db := newDB(t)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-page", func(tx *gorm.DB) {
		// The count has no ORDER BY, the page query has: only the page fails.
		if _, ordered := tx.Statement.Clauses["ORDER BY"]; ordered {
			_ = tx.AddError(fmt.Errorf("page refused"))
		}
	}))
	_, _, err := repository.NewRepo(db).ListActivations(context.Background(), domain.Filter{}, 0, 1)
	assert.ErrorContains(t, err, "db list activations failed")
}

// A second transaction that locks an activation waits for the first to end: finishers take turns,
// and the second sees the first's result. The first holds the lock until pg_stat_activity shows the
// second waiting on it (deterministic, no sleeps).
func TestLockActivation_AnotherTransactionWaitsForTheHolder(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a := newActivation(1, "so")
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateActivation(ctx, a); return err }))

	holding, release := make(chan struct{}), make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- run(t, db, func(ctx context.Context) error {
			locked, err := repo.LockActivation(ctx, a.ID)
			if err != nil {
				return err
			}
			close(holding)
			<-release
			locked.Complete("ref", "ok", t0)
			return repo.SaveResult(ctx, locked)
		})
	}()
	<-holding

	var seen domain.Activation
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- run(t, db, func(ctx context.Context) error {
			var err error
			seen, err = repo.LockActivation(ctx, a.ID)
			return err
		})
	}()
	require.Eventually(t, func() bool {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%FOR UPDATE%'`).Scan(&n).Error)
		return n == 1
	}, 30*time.Second, 20*time.Millisecond, "the second transaction must be waiting for the row lock")
	select {
	case err := <-waiterDone:
		_ = err
		t.Fatal("the second transaction did not wait")
	default:
	}

	close(release)
	require.NoError(t, <-holderDone)
	require.NoError(t, <-waiterDone)
	assert.Equal(t, domain.StateCompleted, seen.State, "the waiter sees the holder's committed result")
}

func newDeactivation(n int) domain.Deactivation {
	return domain.NewDeactivation(testID(100+n), domain.DeactivationRequest{
		ExternalID: fmt.Sprintf("term:%d", n), ServiceOrderID: "term", ItemID: fmt.Sprint(n), SagaID: "saga",
		ActivationExternalID: "so-1:1", SpecificationID: "RFS_GPON",
	}, t0)
}

func TestDeactivation_StoresOncePerExternalIDAndRoundTripsTheResult(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	d := newDeactivation(1)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		stored, inserted, err := repo.CreateDeactivation(ctx, d)
		require.NoError(t, err)
		assert.True(t, inserted)
		assert.Equal(t, d, stored)
		return nil
	}))
	dup := newDeactivation(2)
	dup.ExternalID = d.ExternalID
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		stored, inserted, err := repo.CreateDeactivation(ctx, dup)
		require.NoError(t, err)
		assert.False(t, inserted)
		assert.Equal(t, d.ID, stored.ID)
		return nil
	}))

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		locked, err := repo.LockDeactivation(ctx, d.ID)
		require.NoError(t, err)
		locked.Complete("ref-1", t0.Add(time.Hour))
		return repo.SaveDeactivation(ctx, locked)
	}))

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		got, err := repo.LockDeactivation(ctx, d.ID)
		require.NoError(t, err)
		assert.Equal(t, domain.StateCompleted, got.State)
		assert.Equal(t, "ref-1", got.ConfigurationRef)
		assert.Equal(t, t0.Add(time.Hour), *got.CompletedAt)
		_, err = repo.LockDeactivation(ctx, testID(999))
		assert.ErrorIs(t, err, domain.ErrNotFound)
		return nil
	}))
}

func TestFindActivationByExternalID(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a := newActivation(1, "so-1")
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateActivation(ctx, a); return err }))

	got, err := repo.FindActivationByExternalID(context.Background(), a.ExternalID)
	require.NoError(t, err)
	assert.Equal(t, a.ID, got.ID)
	_, err = repo.FindActivationByExternalID(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestDeactivationWritesNeedATransactionAndReportFailures(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	_, _, err := repo.CreateDeactivation(ctx, newDeactivation(1))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = repo.LockDeactivation(ctx, testID(101))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.SaveDeactivation(ctx, newDeactivation(1)), repository.ErrNoTransaction)

	d := newDeactivation(1)
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateDeactivation(ctx, d); return err }))
	broken := func(fn func(context.Context) error) error {
		return repository.NewTransactionManager(db).Run(ctx, func(ctx context.Context) error {
			tx, _ := repository.WriteTx(ctx)
			require.NoError(t, tx.Exec("ALTER TABLE deactivations RENAME TO deactivations_gone").Error)
			return fn(ctx)
		})
	}
	assert.ErrorContains(t, broken(func(ctx context.Context) error {
		_, _, err := repo.CreateDeactivation(ctx, newDeactivation(2))
		return err
	}), "db create deactivation failed")
	assert.ErrorContains(t, broken(func(ctx context.Context) error { _, err := repo.LockDeactivation(ctx, d.ID); return err }), "db read deactivation failed")
	assert.ErrorContains(t, broken(func(ctx context.Context) error { return repo.SaveDeactivation(ctx, d) }), "db save deactivation result failed")
}

func TestCreateDeactivation_ReportsAFailedReadAfterAConflict(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	d := newDeactivation(1)
	require.NoError(t, run(t, db, func(ctx context.Context) error { _, _, err := repo.CreateDeactivation(ctx, d); return err }))
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-read-deac", func(tx *gorm.DB) {
		_ = tx.AddError(fmt.Errorf("read refused"))
	}))

	err := run(t, db, func(ctx context.Context) error {
		dup := newDeactivation(2)
		dup.ExternalID = d.ExternalID
		_, _, err := repo.CreateDeactivation(ctx, dup)
		return err
	})

	assert.ErrorContains(t, err, "db read deactivation failed")
}

func claimActs(t *testing.T, db *gorm.DB, before time.Time, limit int) []domain.Activation {
	t.Helper()
	var out []domain.Activation
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) {
		out, err = repository.NewRepo(db).ClaimStaleActivations(ctx, before, t0.Add(time.Hour), limit)
		return err
	}))
	return out
}

func claimDeacts(t *testing.T, db *gorm.DB, before time.Time, limit int) []domain.Deactivation {
	t.Helper()
	var out []domain.Deactivation
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) {
		out, err = repository.NewRepo(db).ClaimStaleDeactivations(ctx, before, t0.Add(time.Hour), limit)
		return err
	}))
	return out
}

func TestClaimStale_ReturnsOnlyOldRequestedCommandsOldestFirst(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	old1, old2, fresh, done := newActivation(1, "so"), newActivation(2, "so"), newActivation(30, "so"), newActivation(4, "so")
	oldD, doneD := newDeactivation(1), newDeactivation(2)
	freshD := newDeactivation(3)
	freshD.UpdatedAt = t0.Add(time.Hour)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		for _, a := range []domain.Activation{old2, old1, fresh, done} {
			if _, _, err := repo.CreateActivation(ctx, a); err != nil {
				return err
			}
		}
		for _, d := range []domain.Deactivation{oldD, doneD, freshD} {
			if _, _, err := repo.CreateDeactivation(ctx, d); err != nil {
				return err
			}
		}
		done.Complete("ref", "ok", t0.Add(time.Second))
		doneD.Complete("ref", t0.Add(time.Second))
		if err := repo.SaveResult(ctx, done); err != nil {
			return err
		}
		return repo.SaveDeactivation(ctx, doneD)
	}))
	before := t0.Add(10 * time.Second)

	acts := claimActs(t, db, before, 10)
	require.Len(t, acts, 2, "a finished or a recently handled activation is left alone")
	assert.Equal(t, []string{old1.ID, old2.ID}, []string{acts[0].ID, acts[1].ID}, "oldest first")
	assert.Empty(t, claimActs(t, db, before, 10), "a claimed activation is not stale any more")

	acts = claimActs(t, db, t0.Add(2*time.Hour), 1)
	assert.Len(t, acts, 1, "the limit applies")

	deacts := claimDeacts(t, db, before, 10)
	require.Len(t, deacts, 1)
	assert.Equal(t, oldD.ID, deacts[0].ID)
	assert.Empty(t, claimDeacts(t, db, before, 10))
	got, err := repo.GetActivation(context.Background(), old1.ID)
	require.NoError(t, err)
	assert.True(t, t0.Add(time.Hour).Equal(got.UpdatedAt), "the claim bumps the last update")
}

func TestClaimStale_RunsOutsideATransactionNever(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	_, err := repo.ClaimStaleActivations(context.Background(), t0, t0, 1)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = repo.ClaimStaleDeactivations(context.Background(), t0, t0, 1)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

func TestClaimStale_ReportFailedQueriesAndUpdates(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a, d := newActivation(1, "so"), newDeactivation(1)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		if _, _, err := repo.CreateActivation(ctx, a); err != nil {
			return err
		}
		_, _, err := repo.CreateDeactivation(ctx, d)
		return err
	}))
	claim := func() error {
		return run(t, db, func(ctx context.Context) error {
			if _, err := repo.ClaimStaleActivations(ctx, t0.Add(time.Minute), t0, 1); err != nil {
				return err
			}
			_, err := repo.ClaimStaleDeactivations(ctx, t0.Add(time.Minute), t0, 1)
			return err
		})
	}

	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fail-claim-update", func(tx *gorm.DB) {
		_ = tx.AddError(fmt.Errorf("update refused"))
	}))
	assert.ErrorContains(t, claim(), "db claim stale activations failed")
	require.NoError(t, db.Callback().Update().Remove("fail-claim-update"))
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail-stale", func(tx *gorm.DB) {
		_ = tx.AddError(fmt.Errorf("query refused"))
	}))
	assert.ErrorContains(t, claim(), "db claim stale activations failed")
	require.NoError(t, db.Callback().Query().Remove("fail-stale"))
}

func TestDefer_MovesOnlyAStillRequestedCommandOutOfTheStaleWindow(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	pending, done := newActivation(1, "so"), newActivation(2, "so")
	pendingD, doneD := newDeactivation(1), newDeactivation(2)
	at := t0.Add(time.Hour)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		for _, a := range []domain.Activation{pending, done} {
			if _, _, err := repo.CreateActivation(ctx, a); err != nil {
				return err
			}
		}
		for _, d := range []domain.Deactivation{pendingD, doneD} {
			if _, _, err := repo.CreateDeactivation(ctx, d); err != nil {
				return err
			}
		}
		done.Complete("ref", "ok", t0.Add(time.Second))
		doneD.Complete("ref", t0.Add(time.Second))
		if err := repo.SaveResult(ctx, done); err != nil {
			return err
		}
		if err := repo.SaveDeactivation(ctx, doneD); err != nil {
			return err
		}
		for _, id := range []string{pending.ID, done.ID} {
			if err := repo.DeferActivation(ctx, id, at); err != nil {
				return err
			}
		}
		for _, id := range []string{pendingD.ID, doneD.ID} {
			if err := repo.DeferDeactivation(ctx, id, at); err != nil {
				return err
			}
		}
		return nil
	}))

	assert.Empty(t, claimActs(t, db, t0.Add(30*time.Minute), 10), "the deferred activation is no longer stale")
	got, err := repo.GetActivation(context.Background(), pending.ID)
	require.NoError(t, err)
	assert.True(t, at.Equal(got.UpdatedAt))
	got, err = repo.GetActivation(context.Background(), done.ID)
	require.NoError(t, err)
	assert.True(t, t0.Add(time.Second).Equal(got.UpdatedAt), "a finished activation keeps its last update")
	assert.Empty(t, claimDeacts(t, db, t0.Add(30*time.Minute), 10))
}

func TestDefer_ReportsFailures(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	assert.Error(t, repo.DeferActivation(context.Background(), "x", t0), "outside a transaction")
	assert.Error(t, repo.DeferDeactivation(context.Background(), "x", t0), "outside a transaction")

	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fail-defer", func(tx *gorm.DB) {
		_ = tx.AddError(fmt.Errorf("update refused"))
	}))
	err := run(t, db, func(ctx context.Context) error { return repo.DeferActivation(ctx, "x", t0) })
	assert.ErrorContains(t, err, "db defer activation failed")
	err = run(t, db, func(ctx context.Context) error { return repo.DeferDeactivation(ctx, "x", t0) })
	assert.ErrorContains(t, err, "db defer deactivation failed")
}
