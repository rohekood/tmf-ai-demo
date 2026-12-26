package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/usecase"
)

// clockSetup is a service whose clock the test moves.
func clockSetup(rules domain.SLARules) (*usecase.Service, *memRepo, *pub, *time.Time) {
	repo, p := newRepo(), &pub{}
	clock := at
	uc := usecase.New(repo, &tx{repo: repo}, p, usecase.WithClock(func() time.Time { return clock }), usecase.WithSLARules(rules))
	return uc, repo, p, &clock
}

func TestOpenTicket_StartsTheClockFromTheRuleTable(t *testing.T) {
	uc, _, _, _ := clockSetup(domain.SLARules{"major/*": 90 * time.Minute})
	tk := open(t, uc)
	require.NotNil(t, tk.ExpectedResolutionDate)
	assert.Equal(t, at.Add(90*time.Minute), *tk.ExpectedResolutionDate)

	uc, _, _, _ = setup()
	tk = open(t, uc)
	assert.Equal(t, at.Add(4*time.Hour), *tk.ExpectedResolutionDate, "the default rules apply")
}

func TestBreachOverdue_BreachesOnceAndOnlyAfterTheDueDate(t *testing.T) {
	ctx := context.Background()
	uc, repo, p, clock := clockSetup(domain.SLARules{"major/*": time.Hour})
	tk := open(t, uc)

	n, err := uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "not due yet")

	*clock = at.Add(time.Hour + time.Second)
	n, err = uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Len(t, p.breached, 1)
	assert.Equal(t, tk.ID, p.breached[0].ID)
	require.NotNil(t, repo.tickets[tk.ID].SLABreachedAt)
	assert.Equal(t, domain.StatusAcknowledged, repo.tickets[tk.ID].Status, "a breach is not a status change")

	*clock = at.Add(5 * time.Hour)
	n, err = uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Len(t, p.breached, 1, "the event is published once")
}

func TestBreachOverdue_ANoLongerOpenTicketNeverBreaches(t *testing.T) {
	ctx := context.Background()
	for _, to := range []string{domain.StatusResolved, domain.StatusCancelled} {
		uc, _, p, clock := clockSetup(domain.SLARules{"major/*": time.Hour})
		tk := open(t, uc)
		_, err := uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: to, Resolution: "fixed"})
		require.NoError(t, err)
		if to == domain.StatusResolved {
			_, err = uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusClosed})
			require.NoError(t, err)
		}

		*clock = at.Add(10 * time.Hour)
		n, err := uc.BreachOverdue(ctx)

		require.NoError(t, err)
		assert.Zero(t, n, to)
		assert.Empty(t, p.breached, to)
	}
}

func TestBreachOverdue_ASkippedOrChangedTicketIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	uc, repo, p, clock := clockSetup(domain.SLARules{"major/*": time.Hour})
	tk := open(t, uc)
	*clock = at.Add(2 * time.Hour)

	repo.lockedByOther = map[string]bool{tk.ID: true}
	n, err := uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "another replica holds the row")

	repo.lockedByOther = nil
	repo.staleLock = true
	n, err = uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "the ticket was resolved between the listing and the lock")
	assert.Empty(t, p.breached)
}

func TestBreachOverdue_Failures(t *testing.T) {
	ctx := context.Background()
	for _, op := range []string{"listOverdue", "lockOverdue", "saveBreach"} {
		uc, repo, p, clock := clockSetup(domain.SLARules{"major/*": time.Hour})
		open(t, uc)
		*clock = at.Add(2 * time.Hour)
		repo.failOn = op
		n, err := uc.BreachOverdue(ctx)
		assert.ErrorIs(t, err, errBoom, op)
		assert.Zero(t, n, op)
		assert.Empty(t, p.breached, op)
	}

	uc, repo, p, clock := clockSetup(domain.SLARules{"major/*": time.Hour})
	tk := open(t, uc)
	*clock = at.Add(2 * time.Hour)
	p.failOn = "breached"
	_, err := uc.BreachOverdue(ctx)
	assert.ErrorIs(t, err, errBoom)
	assert.Nil(t, repo.tickets[tk.ID].SLABreachedAt, "no breach without its event")
}
