package privacy_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
	"tmf/services/customer-management/internal/privacy"
)

func TestReplayRequestReErasesACustomerThatCameBack(t *testing.T) {
	r := newRig(t)
	req := kit.Request{RequestID: "req-1", CustomerRef: r.keys.CustomerRef("cust-1"), CustomerID: "cust-1", RequestedAt: time.Now()}

	id, err := r.svc.ReplayRequest(ctx, req)

	require.NoError(t, err)
	assert.Equal(t, "req-1", id)
	assert.Equal(t, []string{"cust-1"}, r.repo.deleted, "the restored customer is deleted again")
	assert.Equal(t, []string{"cust-1"}, r.store.redacted)
	assert.Equal(t, []string{"cust-1"}, r.store.scrubbed)
	assert.Equal(t, []string{"evt.customer.deleted:cust-1"}, r.events.events, "every consumer is asked to erase again")
	row := r.store.rows["req-1"]
	assert.Equal(t, domain.ErasureDeleted, row.State, "the ledger row is restored")
	assert.Equal(t, domain.RequesterSystem, row.RequestedBy, "the ledger holds a requester kind, never an identifier")
	assert.NotContains(t, row.IDEncrypted, "cust-1")

	// Idempotent: the customer is gone now, the event is published again.
	_, err = r.svc.ReplayRequest(ctx, req)
	require.NoError(t, err)
	assert.Len(t, r.events.events, 2)
}

func TestReplayRequestErrors(t *testing.T) {
	r := newRig(t)
	req := kit.Request{RequestID: "req-1", CustomerRef: r.keys.CustomerRef("cust-1"), CustomerID: "cust-1", RequestedAt: time.Now()}

	_, err := r.svc.ReplayRequest(ctx, kit.Request{RequestID: "bad id", CustomerID: "cust-1"})
	assert.ErrorContains(t, err, "request id")

	for name, mod := range map[string]func(e error){
		"delete":  func(e error) { r.repo.delErr = e },
		"redact":  func(e error) { r.store.errs["RedactAudit"] = e },
		"scrub":   func(e error) { r.store.errs["ScrubOutbox"] = e },
		"publish": func(e error) { r.events.err = e },
		"restore": func(e error) { r.store.errs["Restore"] = e },
		"strip":   func(e error) { r.store.errs["StripOutboxIdentity"] = e },
		"lookup":  func(e error) { r.repo.getErr = e },
	} {
		mod(errors.New(name + " failed"))
		_, err := r.svc.ReplayRequest(ctx, req)
		assert.ErrorContains(t, err, name+" failed")
		mod(nil)
	}
}

func TestReplayAllReplaysTheRequestsAndStopsAtTheFirstFailure(t *testing.T) {
	r := newRig(t)
	r.repo.customers["cust-2"] = true
	mk := func(id string) kit.Request {
		return kit.Request{RequestID: "req-" + id, CustomerRef: r.keys.CustomerRef(id), CustomerID: id, RequestedAt: time.Now()}
	}
	r.store.restoredID = "row-reused"

	ids, err := r.svc.ReplayAll(ctx, &kit.ReplaySet{Requests: []kit.Request{mk("cust-1"), mk("cust-2")}})

	require.NoError(t, err)
	assert.Equal(t, []string{"row-reused", "row-reused"}, ids)

	r.store.errs["Restore"] = errors.New("boom")
	ids, err = r.svc.ReplayAll(ctx, &kit.ReplaySet{Requests: []kit.Request{mk("cust-1")}})
	assert.ErrorContains(t, err, "replay request req-cust-1")
	assert.Empty(t, ids)
}

func TestWaitCompletePollsUntilEveryRequestIsCompleted(t *testing.T) {
	r := newRig(t)
	a, b := r.record("cust-1"), "missing"
	r.store.rows[a].State = domain.ErasureDeleted
	go func() {
		time.Sleep(20 * time.Millisecond)
		r.store.mu.Lock()
		r.store.rows[a].State = domain.ErasureCompleted
		r.store.mu.Unlock()
	}()

	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	left, err := r.svc.WaitComplete(wctx, []string{a}, time.Millisecond)
	require.NoError(t, err)
	assert.Empty(t, left)

	// A row the ledger lost is an error; a request that never completes ends with the timeout.
	_, err = r.svc.WaitComplete(ctx, []string{b}, time.Millisecond)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	r.store.mu.Lock()
	r.store.rows[a].State = domain.ErasureDeleted
	r.store.mu.Unlock()
	tctx, tcancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer tcancel()
	left, err = r.svc.WaitComplete(tctx, []string{a}, time.Millisecond)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, []string{a}, left)
}

func TestParseJournalKey(t *testing.T) {
	ref, id, ok := privacy.ParseJournalKey(kit.RequestPrefix, "requests/abc/req-1")
	assert.True(t, ok)
	assert.Equal(t, "abc", ref)
	assert.Equal(t, "req-1", id)
	for _, k := range []string{"voids/abc/req-1", "requests/abc", "requests//req", "requests/abc/", "requests/a/b/c", "requests/"} {
		_, _, ok := privacy.ParseJournalKey(kit.RequestPrefix, k)
		assert.False(t, ok, k)
	}
}

func TestReplayWithoutTheLedgerKeyMatchesRefsAgainstTheRestoredCustomers(t *testing.T) {
	r := newRig(t)
	r.repo.customers["cust-2"] = true
	r.repo.customers["cust-3"] = true
	r.store.customers = []string{"cust-1", "cust-2", "cust-3"}
	// The journal as a read-only operator sees it, with the ledger key lost: only object keys are usable.
	for _, id := range []string{"cust-1", "cust-3", "gone-customer"} {
		_, err := r.journal.AppendRequest(ctx, "req-"+id, id)
		require.NoError(t, err)
	}
	_, err := r.journal.AppendVoid(ctx, "req-cust-3", r.keys.CustomerRef("cust-3"), "mistake", "op")
	require.NoError(t, err)
	r.journal.objects["requests/not-a-valid-key"] = []byte("x")
	r.svc = newServiceWithKeys(r, consumerKeys(t))

	replayed, skipped, unmatched, err := r.svc.ReplayWithoutLedgerKey(ctx, r.journal)

	require.NoError(t, err)
	assert.Equal(t, []string{r.keys.CustomerRef("gone-customer")}, unmatched,
		"the ref no restored customer has is listed (erased before the backup); a matched or voided one is not")
	assert.Equal(t, []string{"req-cust-1"}, replayed, "cust-1 matches by ref and is re-erased")
	assert.Equal(t, []string{"req-cust-3"}, skipped, "a voided request is skipped, cautiously")
	assert.Equal(t, []string{"cust-1"}, r.repo.deleted)
	row := r.store.rows["req-cust-1"]
	assert.Equal(t, "ledger-key-lost", row.IDEncrypted, "nothing can be sealed without the ledger key")
	assert.Contains(t, r.repo.customers, "cust-2", "a customer no entry names is untouched")
}

func TestReplayWithoutTheLedgerKeyPagesAndReportsFailures(t *testing.T) {
	r := newRig(t)
	r.svc = newServiceWithKeys(r, consumerKeys(t))
	r.repo.customers = map[string]bool{}
	for i := 0; i < 1001; i++ {
		id := fmt.Sprintf("c-%04d", i)
		r.repo.customers[id] = true
		r.store.customers = append(r.store.customers, id)
	}
	_, err := r.journal.AppendRequest(ctx, "req-last", "c-1000")
	require.NoError(t, err)

	replayed, _, _, err := r.svc.ReplayWithoutLedgerKey(ctx, r.journal)
	require.NoError(t, err)
	assert.Equal(t, []string{"req-last"}, replayed, "a customer on the third page is found")

	r.store.errs["CustomerIDs"] = errors.New("page failed")
	_, _, _, err = r.svc.ReplayWithoutLedgerKey(ctx, r.journal)
	assert.ErrorContains(t, err, "page failed")
	r.store.errs["CustomerIDs"] = nil

	r.store.errs["Restore"] = errors.New("restore failed")
	_, _, _, err = r.svc.ReplayWithoutLedgerKey(ctx, r.journal)
	assert.ErrorContains(t, err, "replay request req-last")

	_, _, _, err = r.svc.ReplayWithoutLedgerKey(ctx, failingReader{kit.VoidPrefix})
	assert.ErrorContains(t, err, "list voids")
	_, _, _, err = r.svc.ReplayWithoutLedgerKey(ctx, failingReader{kit.RequestPrefix})
	assert.ErrorContains(t, err, "list requests")
}

type failingReader struct{ prefix string }

func (f failingReader) List(_ context.Context, prefix string) ([]string, error) {
	if prefix == f.prefix {
		return nil, errors.New("list failed")
	}
	return nil, nil
}

func (f failingReader) Get(context.Context, string) ([]byte, error) { return nil, errors.New("unused") }

func TestCollectorExposesThePendingAndOverdueGauges(t *testing.T) {
	r := newRig(t)
	r.store.pending, r.store.overdue = 3, 1
	c := privacy.NewCollector(r.store, privacy.DefaultReportAfter)

	require.NoError(t, testutil.CollectAndCompare(c, stringsReader(`
# HELP customer_erasures_overdue Erasure requests not complete after the reporting period (72 hours): the alert fires when this is above 0.
# TYPE customer_erasures_overdue gauge
customer_erasures_overdue 1
# HELP customer_erasures_pending Erasure requests that are not complete (committed or deleted, waiting for confirmations).
# TYPE customer_erasures_pending gauge
customer_erasures_pending 3
`)))
	assert.Equal(t, 72*time.Hour, privacy.DefaultReportAfter)

	r.store.errs["Counts"] = errors.New("db down")
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(c))
	_, err := reg.Gather()
	assert.ErrorContains(t, err, "db down", "a failed read is a scrape error, not a made-up zero")
}

func TestReplayLeavesACustomerCreatedAgainAfterTheErasureAlone(t *testing.T) {
	r := newRig(t)
	requestedAt := time.Now().Add(-time.Hour)
	r.repo.created = map[string]time.Time{"cust-1": requestedAt.Add(time.Minute)} // re-created after the request
	req := kit.Request{RequestID: "req-1", CustomerRef: r.keys.CustomerRef("cust-1"), CustomerID: "cust-1", RequestedAt: requestedAt}

	id, err := r.svc.ReplayRequest(ctx, req)

	require.NoError(t, err)
	assert.Empty(t, id, "a skipped request has no ledger row id")
	assert.Empty(t, r.repo.deleted, "the new customer is not deleted")
	assert.Empty(t, r.events.events, "nothing is published")
	assert.Empty(t, r.store.rows, "nothing is restored")
	assert.Empty(t, r.store.redacted)

	// ReplayAll skips it without stopping or waiting for it; the older customer is still replayed.
	r.repo.customers["cust-2"] = true
	r.repo.created["cust-2"] = requestedAt.Add(-time.Minute)
	ids, err := r.svc.ReplayAll(ctx, &kit.ReplaySet{Requests: []kit.Request{req,
		{RequestID: "req-2", CustomerRef: r.keys.CustomerRef("cust-2"), CustomerID: "cust-2", RequestedAt: requestedAt}}})
	require.NoError(t, err)
	assert.Equal(t, []string{"req-2"}, ids)
	assert.Equal(t, []string{"cust-2"}, r.repo.deleted)
}

func TestReplayStripsTheIdentityHeadersAndRunsAsTheReplayUser(t *testing.T) {
	r := newRig(t)
	req := kit.Request{RequestID: "req-1", CustomerRef: r.keys.CustomerRef("cust-1"), CustomerID: "cust-1", RequestedAt: time.Now()}
	_, err := r.svc.ReplayRequest(context.WithValue(ctx, domain.UserContextKey, "cust-1"), req)
	require.NoError(t, err)
	assert.Equal(t, []string{"cust-1"}, r.store.stripped)
	assert.Equal(t, privacy.ReplayUser, r.tm.users[len(r.tm.users)-1])
}
