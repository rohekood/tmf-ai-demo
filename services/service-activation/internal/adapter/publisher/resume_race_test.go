package publisher_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-activation/internal/adapter/publisher"
	"tmf/services/service-activation/internal/adapter/repository"
	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
	"tmf/services/service-activation/internal/usecase"
)

// countingNet counts the NMS calls per external id / configuration reference, and is slow enough
// that two replicas resuming at once overlap.
type countingNet struct {
	mu        sync.Mutex
	applied   map[string]int
	rolled    map[string]int
	callDelay time.Duration
}

func newCountingNet() *countingNet {
	return &countingNet{applied: map[string]int{}, rolled: map[string]int{}, callDelay: 50 * time.Millisecond}
}

func (n *countingNet) Apply(_ context.Context, r domain.ActivationRequest) (string, error) {
	time.Sleep(n.callDelay)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.applied[r.ExternalID]++
	return "ref:" + r.ExternalID, nil
}

func (n *countingNet) Rollback(_ context.Context, ref string) error {
	time.Sleep(n.callDelay)
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rolled[ref]++
	return nil
}

type passingTester struct{}

func (passingTester) Test(context.Context, domain.ActivationRequest, string) (ports.TestResult, error) {
	return ports.TestResult{Passed: true, Detail: "ok"}, nil
}

var created = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

// seedStale stores activations act-0..n-1 and deactivations deact-0..n-1 (of activations that
// completed) that were last updated long ago, as if the consumer had given up on them.
func seedStale(t *testing.T, db *gorm.DB, n int) {
	t.Helper()
	repo := repository.NewRepo(db)
	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		for i := 0; i < n; i++ {
			req := domain.ActivationRequest{ExternalID: fmt.Sprintf("act-%d", i), ServiceOrderID: "so", ItemID: fmt.Sprint(i), SpecificationID: "RFS_GPON"}
			if _, _, err := repo.CreateActivation(ctx, domain.New(fmt.Sprintf("00000000-0000-4000-8000-%012d", i), req, created)); err != nil {
				return err
			}
			base := domain.ActivationRequest{ExternalID: fmt.Sprintf("done-%d", i), ServiceOrderID: "so", ItemID: fmt.Sprint(i), SpecificationID: "RFS_GPON"}
			done := domain.New(fmt.Sprintf("00000000-0000-4000-8001-%012d", i), base, created)
			if _, _, err := repo.CreateActivation(ctx, done); err != nil {
				return err
			}
			done.Complete("cfg-"+base.ExternalID, "ok", created.Add(time.Second))
			if err := repo.SaveResult(ctx, done); err != nil {
				return err
			}
			d := domain.NewDeactivation(fmt.Sprintf("00000000-0000-4000-8002-%012d", i), domain.DeactivationRequest{
				ExternalID: fmt.Sprintf("deact-%d", i), ServiceOrderID: "term", ItemID: fmt.Sprint(i),
				ActivationExternalID: base.ExternalID, SpecificationID: "RFS_GPON",
			}, created)
			if _, _, err := repo.CreateDeactivation(ctx, d); err != nil {
				return err
			}
		}
		return nil
	}))
}

func newResumer(db *gorm.DB, net ports.Network) *usecase.Service {
	return usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), net, passingTester{})
}

// Two replicas resume the same stale commands at once: every command gets exactly one NMS call,
// because a replica claims a command (FOR UPDATE SKIP LOCKED, last update bumped) before calling
// the network and a second replica skips it.
func TestResume_TwoReplicasCallTheNMSOncePerCommand(t *testing.T) {
	db := newDB(t)
	const n = 12
	seedStale(t, db, n)
	net := newCountingNet()
	replicas := []*usecase.Service{newResumer(db, net), newResumer(db, net)}

	var wg sync.WaitGroup
	start := make(chan struct{})
	resumed := make([]int, len(replicas))
	errs := make([]error, len(replicas))
	for i, r := range replicas {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// A small batch makes both replicas claim some: the second one claims while the first
			// is still calling the network.
			resumed[i], errs[i] = r.Resume(context.Background(), time.Now().UTC().Add(-time.Minute), 4)
		}()
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	// Drain what the first round left (a batch is at most 4 per kind).
	for round := 0; round < 5; round++ {
		more, err := replicas[round%2].Resume(context.Background(), time.Now().UTC().Add(-time.Minute), 4)
		require.NoError(t, err)
		resumed[0] += more
	}

	assert.Equal(t, 2*n, resumed[0]+resumed[1], "every stale command is resumed once")
	for i := 0; i < n; i++ {
		assert.Equal(t, 1, net.applied[fmt.Sprintf("act-%d", i)], "activation %d", i)
		assert.Equal(t, 1, net.rolled[fmt.Sprintf("cfg-done-%d", i)], "deactivation %d", i)
	}
	assert.Len(t, net.applied, n)
	assert.Len(t, net.rolled, n)
}

// A command another replica has claimed (its claim transaction is still open) is skipped, not waited
// for: the second replica returns at once with nothing to do and makes no NMS call.
func TestResume_SkipsACommandAnotherReplicaIsClaiming(t *testing.T) {
	db := newDB(t)
	seedStale(t, db, 2)
	net := newCountingNet()
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	before := time.Now().UTC().Add(-time.Minute)

	claimed := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- tm.Run(context.Background(), func(ctx context.Context) error {
			if _, err := repo.ClaimStaleActivations(ctx, before, time.Now().UTC(), 10); err != nil {
				return err
			}
			if _, err := repo.ClaimStaleDeactivations(ctx, before, time.Now().UTC(), 10); err != nil {
				return err
			}
			close(claimed)
			<-release
			return nil
		})
	}()
	<-claimed

	done := make(chan struct{})
	var n int
	var err error
	go func() {
		defer close(done)
		n, err = newResumer(db, net).Resume(context.Background(), before, 10)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		close(release)
		t.Fatal("the second replica waited for the rows the first one has claimed")
	}
	close(release)
	require.NoError(t, <-holderDone)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, net.applied)
	assert.Empty(t, net.rolled)
}
