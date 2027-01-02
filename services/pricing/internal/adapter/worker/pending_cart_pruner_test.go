package worker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tmf/services/pricing/internal/adapter/worker"
	"tmf/services/pricing/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pruneRepo records the cutoffs it is asked to prune with; the other Repository methods are not
// used by the pruner.
type pruneRepo struct {
	mu      sync.Mutex
	cutoffs []time.Time
	removed int64
	err     error
	calls   chan struct{}
}

func (r *pruneRepo) PrunePendingCarts(_ context.Context, before time.Time) (int64, error) {
	r.mu.Lock()
	r.cutoffs = append(r.cutoffs, before)
	r.mu.Unlock()
	r.calls <- struct{}{}
	return r.removed, r.err
}

func (*pruneRepo) UpsertPrice(context.Context, domain.ListPrice) error  { return nil }
func (*pruneRepo) RemovePrice(context.Context, string, time.Time) error { return nil }
func (*pruneRepo) GetPrices(context.Context, []string) (map[string]domain.ListPrice, error) {
	return nil, nil
}
func (*pruneRepo) UpsertUsagePrices(context.Context, string, []domain.UsagePrice, time.Time) error {
	return nil
}
func (*pruneRepo) RemoveUsagePrices(context.Context, string, time.Time) error { return nil }
func (*pruneRepo) GetUsagePrice(context.Context, string, string) (domain.UsagePrice, bool, error) {
	return domain.UsagePrice{}, false, nil
}
func (*pruneRepo) UpsertCustomerTier(context.Context, string, string, string, time.Time) error {
	return nil
}
func (*pruneRepo) GetCustomerTier(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (*pruneRepo) UpsertCampaign(context.Context, domain.Campaign) error      { return nil }
func (*pruneRepo) RemoveCampaign(context.Context, string, time.Time) error    { return nil }
func (*pruneRepo) GetCustomerCountry(context.Context, string) (string, error) { return "", nil }
func (*pruneRepo) GetCampaigns(context.Context) ([]domain.Campaign, error)    { return nil, nil }
func (*pruneRepo) SavePendingCart(context.Context, domain.CartSession) error  { return nil }
func (*pruneRepo) DeletePendingCart(context.Context, string, int) error       { return nil }
func (*pruneRepo) PendingCartsOfCustomer(context.Context, string) ([]domain.CartSession, error) {
	return nil, nil
}
func (*pruneRepo) PendingCartsWithOfferings(context.Context, []string) ([]domain.CartSession, error) {
	return nil, nil
}
func (*pruneRepo) SaveEvents(context.Context, []domain.OutboxEvent) error { return nil }

func TestPendingCartPruner_PrunesAtStartAndOnEveryTickThenStops(t *testing.T) {
	for name, tc := range map[string]struct {
		removed int64
		err     error
	}{"removed": {removed: 2}, "nothing": {}, "failure is logged": {err: errors.New("db down")}} {
		t.Run(name, func(t *testing.T) {
			repo := &pruneRepo{removed: tc.removed, err: tc.err, calls: make(chan struct{}, 10000)}
			p := worker.NewPendingCartPruner(repo, time.Hour, 10*time.Millisecond)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			start := time.Now()
			go func() { defer close(done); p.Start(ctx) }()
			for range 2 { // the initial pass and at least one tick
				select {
				case <-repo.calls:
				case <-time.After(10 * time.Second):
					t.Fatal("the pruner did not run")
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the pruner did not stop")
			}
			repo.mu.Lock()
			defer repo.mu.Unlock()
			require.GreaterOrEqual(t, len(repo.cutoffs), 2)
			// the cutoff is now minus the ttl
			assert.WithinDuration(t, start.Add(-time.Hour), repo.cutoffs[0], 5*time.Second)
		})
	}
}
