package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

const compTimeout = 30 * time.Minute

// laterService is the service of f with a clock the test moves.
func laterService(f *fakeRepoSvc, now *time.Time) *usecase.Service {
	return usecase.New(f.repo, &fakeTM{}, f.pub, usecase.WithClock(func() time.Time { return *now }))
}

func TestRetryCompensations_ResendsAnUnansweredDeactivationUnderTheSameKey(t *testing.T) {
	f, c := compensating(t)
	now := t0.Add(compTimeout / 2)
	svc := laterService(f, &now)

	retried, abandoned, err := svc.RetryCompensations(context.Background(), compTimeout)
	require.NoError(t, err)
	assert.Zero(t, retried+abandoned, "not stale yet")
	assert.Empty(t, f.pub.commands)

	now = t0.Add(compTimeout + time.Second)
	retried, abandoned, err = svc.RetryCompensations(context.Background(), compTimeout)
	require.NoError(t, err)
	assert.Equal(t, 1, retried)
	assert.Zero(t, abandoned)
	cmds := commandsOf(f.pub, domain.CmdServiceDeactivationCreate)
	require.Len(t, cmds, 1)
	assert.Equal(t, c.ExternalID, cmds[0].activation.ExternalID, "same key: Service Activation answers it once")
	assert.Equal(t, c.ActivationExternalID, cmds[0].activation.TargetExternalID)
	assert.Equal(t, 2, f.repo.compensations[0].Attempts)
	assert.Equal(t, domain.CompensationRequested, f.repo.compensations[0].State)
	assert.Equal(t, now, f.repo.compensations[0].UpdatedAt)
	assert.Equal(t, 1, f.repo.compLocked)

	// The send just made restarts the wait.
	retried, _, err = svc.RetryCompensations(context.Background(), compTimeout)
	require.NoError(t, err)
	assert.Zero(t, retried)
	assert.Len(t, f.pub.commands, 1)
}

func TestRetryCompensations_IsBoundedAndAbandonsWithAnAlert(t *testing.T) {
	f, c := compensating(t)
	now := t0
	svc := laterService(f, &now)
	buf := captureLogs(t)

	for i := 1; i < domain.MaxCompensationAttempts; i++ {
		now = now.Add(compTimeout + time.Second)
		retried, abandoned, err := svc.RetryCompensations(context.Background(), compTimeout)
		require.NoError(t, err)
		assert.Equal(t, 1, retried, "attempt %d", i+1)
		assert.Zero(t, abandoned)
	}
	assert.Len(t, f.pub.commands, domain.MaxCompensationAttempts-1, "the first send was before")
	assert.Empty(t, f.pub.alerts)

	now = now.Add(compTimeout + time.Second)
	retried, abandoned, err := svc.RetryCompensations(context.Background(), compTimeout)
	require.NoError(t, err)
	assert.Zero(t, retried)
	assert.Equal(t, 1, abandoned)
	assert.Len(t, f.pub.commands, domain.MaxCompensationAttempts-1, "no send beyond the bound")
	got := f.repo.compensations[0]
	assert.Equal(t, domain.CompensationAbandoned, got.State)
	assert.Equal(t, domain.MaxCompensationAttempts, got.Attempts)
	assert.Contains(t, got.Reason, "no result after 5 attempts")
	require.Len(t, f.pub.alerts, 1)
	assert.Equal(t, c.ExternalID, f.pub.alerts[0].ExternalID)
	assert.Contains(t, buf.String(), "level=ERROR")
	assert.Contains(t, buf.String(), "never answered")

	// Abandoned is final for the retry: nothing is sent or raised again.
	now = now.Add(24 * time.Hour)
	retried, abandoned, err = svc.RetryCompensations(context.Background(), compTimeout)
	require.NoError(t, err)
	assert.Zero(t, retried+abandoned)
	assert.Len(t, f.pub.alerts, 1)
}

func TestRetryCompensations_ASettledOneIsLeftAloneEvenWhenTheCandidateListWentStale(t *testing.T) {
	f, c := compensating(t)
	now := t0.Add(2 * compTimeout)
	svc := laterService(f, &now)
	// The list is read without a lock; the answer lands before the row is locked.
	f.repo.compensations[0].State = domain.CompensationCompleted
	stale := c
	f.repo.compStaleIDs = []string{stale.ExternalID}

	retried, abandoned, err := svc.RetryCompensations(context.Background(), compTimeout)

	require.NoError(t, err)
	assert.Zero(t, retried+abandoned)
	assert.Empty(t, f.pub.commands)
	assert.Empty(t, f.pub.alerts)
}

func TestRetryCompensations_AnAnswerThatJustCameWinsOverTheRetry(t *testing.T) {
	f, c := compensating(t)
	now := t0.Add(2 * compTimeout)
	svc := laterService(f, &now)
	// Listed as stale, but re-sent meanwhile by another replica.
	f.repo.compensations[0].UpdatedAt = now
	f.repo.compStaleIDs = []string{c.ExternalID}

	retried, abandoned, err := svc.RetryCompensations(context.Background(), compTimeout)

	require.NoError(t, err)
	assert.Zero(t, retried+abandoned)
	assert.Empty(t, f.pub.commands)
}

func TestRetryCompensations_Failures(t *testing.T) {
	ctx := context.Background()
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"list":             func(r *fakeRepo, _ *fakePub) { r.compListErr = errBoom },
		"find":             func(r *fakeRepo, _ *fakePub) { r.compFindErr = errBoom },
		"find activation":  func(r *fakeRepo, _ *fakePub) { r.actFindErr = errBoom },
		"save":             func(r *fakeRepo, _ *fakePub) { r.compSaveErr = errBoom },
		"publish":          func(_ *fakeRepo, p *fakePub) { p.cmdErr = errBoom },
		"save abandoned":   func(r *fakeRepo, _ *fakePub) { r.compensations[0].Attempts = 5; r.compSaveErr = errBoom },
		"publish an alert": func(r *fakeRepo, p *fakePub) { r.compensations[0].Attempts = 5; p.alertErr = errBoom },
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := compensating(t)
			now := t0.Add(2 * compTimeout)
			svc := laterService(f, &now)
			arrange(f.repo, f.pub)

			retried, abandoned, err := svc.RetryCompensations(ctx, compTimeout)

			assert.ErrorIs(t, err, errBoom)
			assert.Zero(t, retried+abandoned)
		})
	}
	t.Run("one failing does not stop the rest", func(t *testing.T) {
		f, _ := compensating(t)
		second := f.repo.compensations[0]
		second.ExternalID, second.ActivationExternalID = "x:undo", "x"
		f.repo.compensations = append(f.repo.compensations, second)
		now := t0.Add(2 * compTimeout)
		svc := laterService(f, &now)

		retried, _, err := svc.RetryCompensations(ctx, compTimeout)

		assert.ErrorIs(t, err, domain.ErrNotFound, "the second names an activation that is gone")
		assert.Equal(t, 1, retried)
	})
}
