package privacy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-management/internal/privacy"
)

// The intent is recorded under the customer lock, with the customer checked under it, so a delete
// that commits first is seen and none slips in between (one request per erasure, no void noise).
func TestRecordChecksTheCustomerUnderTheLockOfTheDeleteTransaction(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")

	assert.Equal(t, []string{r.keys.CustomerRef("cust-1")}, r.store.lockedRefs, "Record locks the ref")
	require.NoError(t, r.svc.Process(ctx, id))
	assert.Equal(t, []string{r.keys.CustomerRef("cust-1"), r.keys.CustomerRef("cust-1")}, r.store.lockedRefs,
		"and so does the delete transaction: the two queue on one lock")
}

func TestRecordAnswersWithTheDeleteThatCommittedWhileItWaitedForTheLock(t *testing.T) {
	r := newRig(t)
	first := r.record("cust-1")
	// The second caller read the customer before the delete; its transaction only gets the lock after
	// the delete committed: the check under the lock finds the customer gone.
	r.store.onLock = func() {
		r.store.onLock = nil // once: the delete transaction takes the same lock
		require.NoError(t, r.svc.Process(ctx, first))
	}
	second, err := r.svc.Record(ctx, "cust-1", "alice")

	require.NoError(t, err)
	assert.Equal(t, first, second, "the reply is the request that deleted it, not a new one")
	assert.Len(t, r.store.rows, 1, "no extra request row is left to void")
}

func TestRecordReportsALockFailureAndWritesNothing(t *testing.T) {
	r := newRig(t)
	r.store.errs["LockCustomer"] = errors.New("lock failed")

	_, err := r.svc.Record(ctx, "cust-1", "alice")

	assert.EqualError(t, err, "lock failed")
	assert.Empty(t, r.store.rows)
}

func TestTheLedgerIsPrunedOnlyBeyondTheRetentionAndAsTheSystemUser(t *testing.T) {
	r := newRig(t)
	r.store.pruneN = 3
	before := time.Now().UTC()

	n, err := r.svc.PruneLedger(ctx, 100*24*time.Hour)
	after := time.Now().UTC()

	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	require.Len(t, r.store.pruned, 1)
	cutoff := r.store.pruned[0]
	assert.False(t, cutoff.Before(before.Add(-100*24*time.Hour)) || cutoff.After(after.Add(-100*24*time.Hour)),
		"the cutoff is now minus the retention, not now")
	assert.Equal(t, "system.customer-management", r.tm.users[len(r.tm.users)-1])

	r.store.errs["PruneLedger"] = errors.New("delete failed")
	_, err = r.svc.PruneLedger(ctx, time.Hour)
	assert.EqualError(t, err, "delete failed")
}

// An unset retention and an explicit zero both keep the ledger for ever; the operator is told, naming
// the setting (the runbook and PRODUCTION_SECRETS.md promise the warning).
func TestLedgerPrunerWarnsNamingTheSettingWhenNoRetentionIsSet(t *testing.T) {
	for _, retention := range []time.Duration{0, -time.Hour} {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
		r := newRig(t)
		r.svc.LedgerPruner(ctx, retention, time.Millisecond)
		slog.SetDefault(prev)

		var rec map[string]any
		require.NoError(t, json.Unmarshal(buf.Bytes(), &rec), "exactly one JSON record: %s", buf.String())
		assert.Equal(t, "WARN", rec["level"], retention.String())
		assert.Equal(t, "erasure ledger retention is not set: completed and voided requests are kept for ever", rec["msg"], retention.String())
		assert.Equal(t, "ERASURE_LEDGER_RETENTION", rec["setting"], retention.String())
		assert.Empty(t, r.store.pruned)
	}
}

func TestLedgerPrunerRunsPassesUntilTheContextEndsAndNeverWithoutARetention(t *testing.T) {
	r := newRig(t)
	done := make(chan struct{})
	go func() { r.svc.LedgerPruner(ctx, 0, time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a pruner without a retention must return at once")
	}
	assert.Empty(t, r.store.pruned, "nothing is pruned when no retention is set")

	pctx, cancel := context.WithCancel(ctx)
	passes := make(chan struct{}, 100)
	calls := 0
	r.store.onPrune = func() {
		calls++
		switch calls {
		case 1:
			r.store.pruneN = 2 // a pass that removed rows is logged
		case 2:
			r.store.errs["PruneLedger"] = errors.New("delete failed") // a failing pass is retried
		}
		passes <- struct{}{}
	}
	done = make(chan struct{})
	go func() { r.svc.LedgerPruner(pctx, 24*time.Hour, 2*time.Millisecond); close(done) }()
	<-passes
	<-passes
	<-passes
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pruner did not stop")
	}
}

func TestOperatorVoidRefusesTheSamePersonWhateverTheSpelling(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")

	for _, approver := range []string{"OP-1", " op-1 ", "Op-1\t"} {
		err := r.svc.Void(ctx, id, "why", "op-1", approver)
		assert.ErrorIs(t, err, privacy.ErrSameApprover, approver)
	}
	assert.Empty(t, r.store.voids)
}

func TestMinLedgerRetentionIsNinetyDays(t *testing.T) {
	assert.Equal(t, 90*24*time.Hour, privacy.MinLedgerRetention)
}

// A pass cut short because the service is shutting down is a clean stop: the cancelled context is
// not an ERROR (the clean-shutdown test fails on any ERROR line), while a failure on a live context
// still is.
func TestLedgerPrunerDoesNotLogAnErrorForAPassCutShortByShutdown(t *testing.T) {
	run := func(cancelMidPass bool) string {
		buf := &lockedBuffer{}
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(buf, nil)))
		defer slog.SetDefault(prev)

		r := newRig(t)
		pctx, cancel := context.WithCancel(ctx)
		defer cancel()
		r.store.errs["PruneLedger"] = context.Canceled
		passed := make(chan struct{}, 1)
		r.store.onPrune = func() {
			if cancelMidPass {
				cancel()
			}
			select {
			case passed <- struct{}{}:
			default:
			}
		}
		done := make(chan struct{})
		go func() { r.svc.LedgerPruner(pctx, 24*time.Hour, time.Millisecond); close(done) }()
		<-passed
		if !cancelMidPass {
			// the failure is logged only after the pass returns: wait for it, then stop.
			require.Eventually(t, func() bool { return buf.String() != "" }, 5*time.Second, time.Millisecond)
		}
		cancel()
		<-done
		return buf.String()
	}
	assert.NotContains(t, run(true), "erasure ledger prune failed")
	assert.Contains(t, run(false), "erasure ledger prune failed")
}

// lockedBuffer is a log sink the pruner goroutine writes while the test reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
