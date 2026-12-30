package repository_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/usecase"
)

// gateCustomers answers "Organization" and counts the calls; the first call announces itself on
// entered and waits for release, so a test can run the other replicas while its RPC is in flight.
type gateCustomers struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (g *gateCustomers) PartyType(context.Context, string) (string, error) {
	if g.calls.Add(1) == 1 {
		close(g.entered)
		<-g.release
	}
	return "Organization", nil
}

type noPublisher struct{}

func (noPublisher) PublishOrderSLABreached(context.Context, domain.OrderSLA) error { return nil }

// Replicas that list the same due pending row make one Customer Management call between them: the
// row is claimed before the RPC.
func TestStartPending_OnlyOneOfSeveralReplicasAsksCustomerManagement(t *testing.T) {
	db, repo, tm := orderRepo(t)
	now := t0.Add(time.Hour)
	s := pendingRow(t, now.Add(-time.Minute))
	createClock(t, repo, tm, s)
	customers := &gateCustomers{entered: make(chan struct{}), release: make(chan struct{})}
	replica := func() *usecase.OrderSLA {
		return usecase.NewOrderSLA(repo, repository.NewTransactionManager(db), noPublisher{}, customers,
			usecase.WithOrderClock(func() time.Time { return now }),
			usecase.WithOrderSLARules(domain.OrderSLARules{"*": 5 * time.Hour}))
	}

	first := make(chan int, 1)
	go func() {
		n, err := replica().StartPending(context.Background())
		assert.NoError(t, err)
		first <- n
	}()
	<-customers.entered // replica 1 is inside its RPC

	var wg sync.WaitGroup
	var opened atomic.Int32
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := replica().StartPending(context.Background())
			assert.NoError(t, err)
			opened.Add(int32(n))
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, customers.calls.Load(), "the other replicas asked nobody")
	assert.Zero(t, opened.Load())

	close(customers.release)
	assert.Equal(t, 1, <-first, "the replica that claimed the row opens the clock")
	got, err := repo.FindOrderSLA(context.Background(), s.OrderID)
	require.NoError(t, err)
	assert.Equal(t, domain.OrderSLAOpen, got.Status)
	assert.EqualValues(t, 1, customers.calls.Load())
}

// A replica that dies after claiming leaves the row to the next tick after the lease.
func TestStartPending_ALapsedClaimIsReclaimedAfterTheLease(t *testing.T) {
	db, repo, tm := orderRepo(t)
	now := t0.Add(time.Hour)
	s := pendingRow(t, now.Add(-time.Minute))
	createClock(t, repo, tm, s)
	customers := &gateCustomers{entered: make(chan struct{}), release: make(chan struct{})}
	clock := now
	var mu sync.Mutex
	svc := usecase.NewOrderSLA(repo, repository.NewTransactionManager(db), noPublisher{}, customers,
		usecase.WithOrderClock(func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }),
		usecase.WithOrderSLARules(domain.OrderSLARules{"*": 5 * time.Hour}))

	// the replica dies after claiming (it never decides): after the lease the next tick asks again
	_, err := claimPending(t, repo, tm, s.ID, now, now.Add(domain.OrderLookupClaimLease))
	require.NoError(t, err)
	n, err := svc.StartPending(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Zero(t, customers.calls.Load(), "inside the lease nobody asks")

	mu.Lock()
	clock = now.Add(domain.OrderLookupClaimLease + time.Second)
	mu.Unlock()
	close(customers.release)
	n, err = svc.StartPending(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "after the lease the row is asked again")
}
