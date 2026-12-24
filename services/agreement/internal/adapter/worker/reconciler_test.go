package worker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/agreement/internal/adapter/worker"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

type fakeUC struct {
	mu        sync.Mutex
	limits    []int
	recovered int
	err       error
	calls     chan struct{}
}

func (f *fakeUC) ReconcilePending(_ context.Context, limit int) (int, error) {
	f.mu.Lock()
	f.limits = append(f.limits, limit)
	f.mu.Unlock()
	f.calls <- struct{}{}
	return f.recovered, f.err
}
func (*fakeUC) OrderCompleted(context.Context, domain.OrderCompletedEvent) error { return nil }
func (*fakeUC) GetAgreement(context.Context, string) (domain.Agreement, error) {
	return domain.Agreement{}, nil
}
func (*fakeUC) ListAgreements(context.Context, ports.Filter, int, int) ([]domain.Agreement, error) {
	return nil, nil
}
func (*fakeUC) SignAgreement(context.Context, string, string, string) (domain.Agreement, error) {
	return domain.Agreement{}, nil
}

func TestReconciler_SweepsAtStartAndOnEveryTickThenStops(t *testing.T) {
	for name, tc := range map[string]struct {
		recovered int
		err       error
	}{
		"nothing pending": {},
		"recovered":       {recovered: 2},
		"failing":         {err: errors.New("db down")},
	} {
		t.Run(name, func(t *testing.T) {
			uc := &fakeUC{recovered: tc.recovered, err: tc.err, calls: make(chan struct{}, 10)}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				worker.NewReconciler(uc, 5*time.Millisecond, 7).Start(ctx)
			}()

			for i := 0; i < 3; i++ {
				select {
				case <-uc.calls:
				case <-time.After(5 * time.Second):
					t.Fatal("the reconciler did not sweep again")
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the reconciler did not stop with its context")
			}
			uc.mu.Lock()
			defer uc.mu.Unlock()
			require.GreaterOrEqual(t, len(uc.limits), 3)
			assert.Equal(t, 7, uc.limits[0])
		})
	}
}
