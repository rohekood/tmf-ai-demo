package privacy_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
	"tmf/services/customer-management/internal/privacy"
)

var ctx = context.Background()

func (r *rig) record(id string) string {
	r.t.Helper()
	reqID, err := r.svc.Record(ctx, id, "alice")
	require.NoError(r.t, err)
	return reqID
}

func TestRecordStoresTheIntentWithoutTheClearIDAndReusesAnOpenRequest(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")

	row := r.store.rows[id]
	require.NotNil(t, row)
	assert.Equal(t, domain.ErasureCommitted, row.State)
	assert.Equal(t, r.keys.CustomerRef("cust-1"), row.CustomerRef)
	assert.Equal(t, domain.RequesterStaff, row.RequestedBy, "only the kind of requester is kept")
	assert.Equal(t, []string{"account-payment", "quote"}, row.ExpectedServices)
	assert.NotContains(t, row.IDEncrypted, "cust-1", "the clear id is never stored")
	opened, err := r.keys.OpenID(row.RequestID, row.CustomerRef, row.KeyVersion, row.IDEncrypted)
	require.NoError(t, err)
	assert.Equal(t, "cust-1", opened)
	assert.Zero(t, r.journal.count(kit.RequestPrefix), "recording the intent writes no journal entry yet")
	assert.Empty(t, r.repo.deleted)

	assert.Equal(t, id, r.record("cust-1"), "a repeated request reuses the open one")
	assert.Len(t, r.store.rows, 1)
}

func TestRecordWritesNothingWhenACheckFails(t *testing.T) {
	r := newRig(t)

	_, err := r.svc.Record(ctx, "no-such-customer", "alice")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = r.svc.Record(ctx, "  ", "alice")
	assert.ErrorIs(t, err, domain.ErrInvalidPayload)
	r.repo.getErr = errors.New("db down")
	_, err = r.svc.Record(ctx, "cust-1", "alice")
	assert.EqualError(t, err, "db down")
	r.repo.getErr = nil

	r.store.errs["RecordIntent"] = errors.New("insert failed")
	_, err = r.svc.Record(ctx, "cust-1", "alice")
	assert.EqualError(t, err, "insert failed")
	r.store.errs["RecordIntent"] = nil

	r.tm.err = errors.New("begin failed")
	_, err = r.svc.Record(ctx, "cust-1", "alice")
	assert.EqualError(t, err, "begin failed")

	assert.Empty(t, r.store.rows)
	assert.Zero(t, r.journal.count(kit.RequestPrefix), "a refused request writes no journal entry")
}

func TestRecordFailsWithoutTheLedgerKey(t *testing.T) {
	r := newRig(t)
	r.svc = newServiceWithKeys(r, consumerKeys(t))
	_, err := r.svc.Record(ctx, "cust-1", "alice")
	assert.ErrorIs(t, err, kit.ErrNoLedgerKey)
}

func TestProcessAppendsTheJournalThenDeletesAndPublishes(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")

	require.NoError(t, r.svc.Process(ctx, id))

	assert.Equal(t, 1, r.journal.count(kit.RequestPrefix), "the entry was appended")
	set, err := kit.NewReader(r.keys, r.journal, nil).Replay(ctx)
	require.NoError(t, err)
	require.Len(t, set.Requests, 1)
	assert.Equal(t, "cust-1", set.Requests[0].CustomerID)
	assert.Equal(t, id, set.Requests[0].RequestID)

	assert.Equal(t, []string{"cust-1"}, r.repo.deleted)
	assert.Equal(t, []string{"cust-1"}, r.store.redacted, "the audit copies are redacted in the delete transaction")
	assert.Equal(t, []string{"cust-1"}, r.store.scrubbed, "the customer's own outbox rows are scrubbed")
	assert.Equal(t, []string{"evt.customer.deleted:cust-1"}, r.events.events)
	assert.Equal(t, domain.ErasureDeleted, r.store.rows[id].State)
	assert.Equal(t, "system.customer-management", r.runner.users[len(r.runner.users)-1], "the delete is audited as the system user")
	assert.Equal(t, []string{"cust-1"}, r.store.stripped, "the identity headers of the customer's outbox rows are stripped")

	// Idempotent: a repeat (the worker after the caller) does nothing more.
	require.NoError(t, r.svc.Process(ctx, id))
	assert.Len(t, r.events.events, 1)
}

func TestProcessWhenTheJournalCannotBeWrittenFailsAndKeepsTheIntent(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	r.journal.appendErr = errors.New("bucket unreachable")

	err := r.svc.Process(ctx, id)

	require.ErrorContains(t, err, "bucket unreachable")
	assert.Empty(t, r.repo.deleted, "nothing is deleted before the entry is confirmed")
	assert.Equal(t, domain.ErasureCommitted, r.store.rows[id].State, "the intent stays for the retry")
	require.Len(t, r.store.attempts, 1)

	// The retry after the journal is back finishes the erasure.
	r.journal.appendErr = nil
	n, err := r.svc.RunPending(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{"cust-1"}, r.repo.deleted)
	assert.Equal(t, domain.ErasureDeleted, r.store.rows[id].State)
}

func TestProcessAfterACrashBetweenTheAppendAndTheDeleteCompletesTheRequest(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	// The first attempt appended the entry and then the process died before the delete.
	_, err := r.journal.AppendRequest(ctx, id, "cust-1")
	require.NoError(t, err)

	require.NoError(t, r.svc.Process(ctx, id))

	assert.Equal(t, 1, r.journal.count(kit.RequestPrefix), "the append is idempotent: still one entry")
	assert.Equal(t, []string{"cust-1"}, r.repo.deleted)
}

func TestProcessLeavesAVoidedOrDeletedRequestAlone(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")

	r.store.rows[id].State = domain.ErasureVoided
	require.NoError(t, r.svc.Process(ctx, id))
	r.store.rows[id].State = domain.ErasureCompleted
	require.NoError(t, r.svc.Process(ctx, id))

	assert.Empty(t, r.repo.deleted)
	assert.Zero(t, r.journal.count(kit.RequestPrefix))

	// A void that wins the race between the read and the guard: the guard sees voided, nothing is deleted.
	r.store.rows[id].State = domain.ErasureCommitted
	r.runner.lockErr = nil
	racy := &racingRunner{fakeRunner: r.runner, before: func() { r.store.rows[id].State = domain.ErasureVoided }}
	r.svc = newServiceWithRunner(r, racy)
	require.NoError(t, r.svc.Process(ctx, id))
	assert.Empty(t, r.repo.deleted)
}

func TestProcessErrors(t *testing.T) {
	r := newRig(t)
	_, err := r.svc.Record(ctx, "cust-1", "alice")
	require.NoError(t, err)
	id := r.record("cust-1")

	r.store.errs["Get"] = errors.New("read failed")
	assert.EqualError(t, r.svc.Process(ctx, id), "read failed")
	r.store.errs["Get"] = nil
	assert.ErrorIs(t, r.svc.Process(ctx, "unknown"), domain.ErrNotFound)

	// A delete that fails inside the transaction is retried, not voided.
	r.repo.delErr = errors.New("deadlock")
	require.ErrorContains(t, r.svc.Process(ctx, id), "deadlock")
	assert.Equal(t, domain.ErasureCommitted, r.store.rows[id].State)

	for name, mod := range map[string]func(*rig, error){
		"redact":        func(r *rig, e error) { r.store.errs["RedactAudit"] = e },
		"scrub":         func(r *rig, e error) { r.store.errs["ScrubOutbox"] = e },
		"publish":       func(r *rig, e error) { r.events.err = e },
		"lock":          func(r *rig, e error) { r.runner.lockErr = e },
		"customer lock": func(r *rig, e error) { r.store.errs["LockCustomer"] = e },
	} {
		r.repo.delErr = nil
		r.repo.customers["cust-1"] = true
		mod(r, errors.New(name+" failed"))
		assert.ErrorContains(t, r.svc.Process(ctx, id), name+" failed")
		mod(r, nil)
	}
	assert.Equal(t, domain.ErasureCommitted, r.store.rows[id].State)

	// Recording the failed attempt can itself fail: both causes are reported.
	r.repo.customers["cust-1"] = true // the last loop round deleted it before its lock failed
	r.repo.delErr = errors.New("first")
	r.tm.err = errors.New("tx down")
	err = r.svc.Process(ctx, id)
	assert.ErrorContains(t, err, "first")
	assert.ErrorContains(t, err, "tx down")
}

func TestProcessWithAnUnopenableLedgerIDRecordsTheFailure(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	r.store.rows[id].IDEncrypted = "garbage"

	err := r.svc.Process(ctx, id)

	assert.ErrorContains(t, err, "does not open")
	assert.Empty(t, r.repo.deleted)
}

func TestARefusalThatWillNotGoAwayVoidsTheRequest(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	delete(r.repo.customers, "cust-1") // another request deleted the customer after this one was recorded

	require.NoError(t, r.svc.Process(ctx, id))

	assert.Equal(t, domain.ErasureVoided, r.store.rows[id].State)
	assert.Equal(t, 1, r.journal.count(kit.RequestPrefix), "the entry was appended before the refusal")
	assert.Equal(t, 1, r.journal.count(kit.VoidPrefix), "and a signed void entry cancels it")
	set, err := kit.NewReader(r.keys, r.journal, nil).Replay(ctx)
	require.NoError(t, err)
	assert.Empty(t, set.Requests)
	require.Len(t, set.Voided, 1, "replay skips the voided request")
	require.Len(t, r.store.voids, 1)
	assert.Equal(t, []string{id, "the customer no longer exists", "system.customer-management", ""}, r.store.voids[0])
}

func TestAVoidThatCannotBeWrittenKeepsTheRequestPending(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	delete(r.repo.customers, "cust-1")
	r.journal.voidErr = errors.New("bucket down for voids")

	err := r.svc.Process(ctx, id)

	require.ErrorContains(t, err, "bucket down for voids")
	assert.Equal(t, domain.ErasureCommitted, r.store.rows[id].State, "a transient failure never voids")
	assert.Zero(t, r.journal.count(kit.VoidPrefix))
}

func TestTheErasureNeverRunsAsTheDataSubject(t *testing.T) {
	r := newRig(t)
	own := context.WithValue(ctx, domain.UserContextKey, "cust-1") // a self-service erasure: the context user is the customer

	id, err := r.svc.Record(own, "cust-1", "cust-1")
	require.NoError(t, err)
	assert.Equal(t, domain.RequesterSelf, r.store.rows[id].RequestedBy)
	require.NoError(t, r.svc.Process(own, id))

	for _, u := range append(append([]any{}, r.tm.users...), r.runner.users...) {
		assert.Equal(t, "system.customer-management", u, "no transaction of the erasure is audited as the customer")
	}
	assert.NotEmpty(t, r.tm.users)
	assert.NotEmpty(t, r.runner.users)
	assert.NotEqual(t, "cust-1", r.store.rows[id].RequestedBy, "the row names no identifier of the requester")
}

func TestRequesterKind(t *testing.T) {
	assert.Equal(t, domain.RequesterSelf, privacy.RequesterKind("cust-1", "cust-1"))
	assert.Equal(t, domain.RequesterStaff, privacy.RequesterKind("auth0|agent", "cust-1"))
	assert.Equal(t, domain.RequesterSystem, privacy.RequesterKind("", "cust-1"))
	assert.Equal(t, domain.RequesterSystem, privacy.RequesterKind("system.party", "cust-1"))
}

func TestAServiceWithoutASystemUserUsesTheDefault(t *testing.T) {
	r := newRig(t)
	svc := privacy.New(privacy.Config{}, r.keys, r.journal, r.store, r.runner, r.tm, r.repo, r.events)
	id, err := svc.Record(context.WithValue(ctx, domain.UserContextKey, "cust-1"), "cust-1", "cust-1")
	require.NoError(t, err)
	assert.Equal(t, "system.customer-management", r.tm.users[len(r.tm.users)-1], "the subject's id is never the audit user")
	_ = id
}

func TestARecreatedCustomerIsErasedByANewRequestWhileTheEarlierOneIsDeleted(t *testing.T) {
	r := newRig(t)
	first := r.record("cust-1")
	require.NoError(t, r.svc.Process(ctx, first))
	require.Equal(t, domain.ErasureDeleted, r.store.rows[first].State, "waiting for the other services to confirm")

	// The same id is created again; the earlier request is still deleted (not completed).
	r.repo.customers["cust-1"] = true
	second := r.record("cust-1")
	require.NotEqual(t, first, second, "a customer that exists needs a new request, not the deleted one")
	require.NoError(t, r.svc.Process(ctx, second))

	assert.Equal(t, []string{"cust-1", "cust-1"}, r.repo.deleted, "the new customer is deleted")
	assert.Equal(t, []string{"evt.customer.deleted:cust-1", "evt.customer.deleted:cust-1"}, r.events.events)
	assert.Equal(t, 2, r.journal.count(kit.RequestPrefix), "and journaled under its own request")
}

func TestARedeliveredDeleteAnswersWithTheCommittedRequest(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	require.NoError(t, r.svc.Process(ctx, id))

	for _, state := range []domain.ErasureState{domain.ErasureDeleted, domain.ErasureCompleted} {
		r.store.rows[id].State = state
		again, err := r.svc.Record(ctx, "cust-1", "alice")
		require.NoError(t, err, "the customer is gone but its delete committed: the repeat is a success")
		assert.Equal(t, id, again)
		require.NoError(t, r.svc.Process(ctx, again), "and processing it does nothing more")
	}
	assert.Len(t, r.events.events, 1)

	// Without an erased request the customer is simply unknown, and a failing lookup is reported.
	_, err := r.svc.Record(ctx, "never-existed", "alice")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	r.store.errs["FindErased"] = errors.New("lookup failed")
	_, err = r.svc.Record(ctx, "never-existed", "alice")
	assert.EqualError(t, err, "lookup failed")
}

func TestTheCallerAndTheWorkerRacingTheSameDeleteAreBothSuccesses(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	// The worker commits the delete between the caller's read of the request and its guard.
	racy := &racingRunner{fakeRunner: r.runner, before: func() { r.store.rows[id].State = domain.ErasureDeleted }}
	r.svc = newServiceWithRunner(r, racy)

	require.NoError(t, r.svc.Process(ctx, id), "ErrAlreadyDeleted is not a failure")

	assert.Empty(t, r.store.attempts, "no failed attempt is recorded")
	assert.Equal(t, domain.ErasureDeleted, r.store.rows[id].State)
	assert.Empty(t, r.repo.deleted, "the guard stopped the second delete")
}

func TestAVoidRacingADeleteIsRefusedOrAlreadyDone(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	delete(r.repo.customers, "cust-1")
	// Between the failed delete and the void another worker committed the delete.
	racy := &racingRunner{fakeRunner: r.runner, afterDelete: func() { r.store.rows[id].State = domain.ErasureDeleted }}
	r.svc = newServiceWithRunner(r, racy)
	require.NoError(t, r.svc.Process(ctx, id), "ErrDeleteCommitted: nothing left to refuse")

	// And a void that was already written.
	r2 := newRig(t)
	id2 := r2.record("cust-1")
	delete(r2.repo.customers, "cust-1")
	racy2 := &racingRunner{fakeRunner: r2.runner, afterDelete: func() { r2.store.rows[id2].State = domain.ErasureVoided }}
	r2.svc = newServiceWithRunner(r2, racy2)
	require.NoError(t, r2.svc.Process(ctx, id2))
}

func TestOperatorVoid(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	_, err := r.journal.AppendRequest(ctx, id, "cust-1")
	require.NoError(t, err)

	require.NoError(t, r.svc.Void(ctx, id, "requested in error", "op-1", "op-2"))

	assert.Equal(t, domain.ErasureVoided, r.store.rows[id].State)
	assert.Equal(t, []string{id, "requested in error", "op-1", "op-2"}, r.store.voids[0])
	assert.Equal(t, "op-1", r.runner.users[len(r.runner.users)-1], "audited under the operator")
	set, err := kit.NewReader(r.keys, r.journal, nil).Replay(ctx)
	require.NoError(t, err)
	assert.Len(t, set.Voided, 1)

	// Voided twice, and after the delete.
	assert.ErrorIs(t, r.svc.Void(ctx, id, "again", "op-1", "op-2"), kit.ErrRequestVoided)
	r.store.rows[id].State = domain.ErasureDeleted
	assert.ErrorIs(t, r.svc.Void(ctx, id, "late", "op-1", "op-2"), kit.ErrDeleteCommitted)
}

func TestOperatorVoidValidation(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	for name, c := range map[string]struct {
		reason, op, approver string
		want                 error
	}{
		"no reason":     {" ", "op-1", "op-2", nil},
		"no operator":   {"why", "", "op-2", nil},
		"no approver":   {"why", "op-1", "  ", nil},
		"same approver": {"why", "op-1", "op-1", privacyErrSameApprover},
	} {
		err := r.svc.Void(ctx, id, c.reason, c.op, c.approver)
		require.Error(t, err, name)
		if c.want != nil {
			assert.ErrorIs(t, err, c.want, name)
		}
	}
	assert.Equal(t, domain.ErasureCommitted, r.store.rows[id].State)
	assert.ErrorIs(t, r.svc.Void(ctx, "unknown", "why", "op-1", "op-2"), domain.ErrNotFound)

	r.store.errs["RecordVoid"] = errors.New("write failed")
	_, err := r.journal.AppendRequest(ctx, id, "cust-1")
	require.NoError(t, err)
	assert.ErrorContains(t, r.svc.Void(ctx, id, "why", "op-1", "op-2"), "write failed")
	r.journal.appendErr = errors.New("bucket down")
	r.store.errs["RecordVoid"] = nil
	assert.ErrorContains(t, r.svc.Void(ctx, id, "why", "op-1", "op-2"), "bucket down")
}

func TestRunPendingContinuesPastAStuckRequest(t *testing.T) {
	r := newRig(t)
	r.repo.customers["cust-2"] = true
	stuck := r.record("cust-1")
	other := r.record("cust-2")
	// Only the first customer's delete fails.
	r.repo.delErr = nil
	failing := &selectiveRepo{fakeRepo: r.repo, failID: "cust-1"}
	r.svc = newServiceWithRepo(r, failing)

	n, err := r.svc.RunPending(ctx)

	assert.Equal(t, 2, n)
	require.ErrorContains(t, err, "deadlock")
	assert.Equal(t, domain.ErasureCommitted, r.store.rows[stuck].State)
	assert.Equal(t, domain.ErasureDeleted, r.store.rows[other].State, "one stuck request does not keep the others from being erased")

	r.store.errs["Runnable"] = errors.New("list failed")
	_, err = r.svc.RunPending(ctx)
	assert.EqualError(t, err, "list failed")
}

func TestWorkerRunsPassesUntilTheContextEnds(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	wctx, cancel := context.WithCancel(ctx)
	passes := make(chan struct{}, 100)
	calls := 0
	r.store.onRunnable = func() { // runs in the worker's goroutine
		calls++
		if calls == 3 {
			r.store.errs["Runnable"] = errors.New("list failed") // a failing pass is logged and the worker keeps going
		}
		passes <- struct{}{}
	}
	done := make(chan struct{})
	go func() { r.svc.Worker(wctx, 2*time.Millisecond); close(done) }()

	<-passes // the first pass erases the request
	<-passes
	<-passes
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop")
	}
	assert.Equal(t, domain.ErasureDeleted, r.store.rows[id].State)
}

func TestConfirmationsCompleteTheRequestWhenEveryExpectedServiceConfirmed(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	require.NoError(t, r.svc.Process(ctx, id))
	ref := r.keys.CustomerRef("cust-1")
	handler := r.svc.ConfirmationHandler()
	confirm := func(service string, outcome kit.Outcome) {
		c, err := kit.NewConfirmation(r.keys, service, "cust-1", outcome, time.Now(), map[string]int64{"t": 1})
		require.NoError(t, err)
		body, err := c.Payload()
		require.NoError(t, err)
		require.NoError(t, handler(ctx, body))
	}

	confirm("account-payment", kit.OutcomeErased)
	assert.Equal(t, domain.ErasureDeleted, r.store.rows[id].State, "one of two services is not complete")
	confirm("account-payment", kit.OutcomeErased) // a redelivery
	assert.Equal(t, domain.ErasureDeleted, r.store.rows[id].State)
	confirm("quote", kit.OutcomeRetained)
	assert.Equal(t, domain.ErasureCompleted, r.store.rows[id].State)
	assert.Equal(t, ref, r.store.rows[id].CustomerRef)
	assert.Empty(t, r.store.rows[id].MissingServices())

	// A confirmation of a customer the ledger does not know is acknowledged, never retried.
	c, err := kit.NewConfirmation(r.keys, "quote", "unknown-customer", kit.OutcomeNothingFound, time.Now(), nil)
	require.NoError(t, err)
	body, _ := c.Payload()
	assert.NoError(t, handler(ctx, body))
}

func TestConfirmationHandlerDeadLettersAMalformedBodyAndRetriesAStoreFailure(t *testing.T) {
	r := newRig(t)
	handler := r.svc.ConfirmationHandler()

	for name, body := range map[string]string{
		"not json":      "{",
		"no ref":        `{"service":"quote","outcome":"erased","erasedAt":"2026-12-29T10:00:00Z"}`,
		"bad outcome":   `{"customerRef":"` + strings.Repeat("a", 64) + `","service":"quote","outcome":"maybe","erasedAt":"2026-12-29T10:00:00Z"}`,
		"blank service": `{"customerRef":"` + strings.Repeat("a", 64) + `","service":" ","outcome":"erased","erasedAt":"2026-12-29T10:00:00Z"}`,
	} {
		err := handler(ctx, []byte(body))
		require.Error(t, err, name)
		assert.True(t, isPermanent(err), name+": dead-lettered without retries")
	}

	c, err := kit.NewConfirmation(r.keys, "quote", "cust-1", kit.OutcomeErased, time.Now(), nil)
	require.NoError(t, err)
	body, _ := c.Payload()
	r.store.errs["AddConfirmation"] = errors.New("db down")
	err = handler(ctx, body)
	require.EqualError(t, err, "db down")
	assert.False(t, isPermanent(err), "a database failure is retried")
}

// assertNoTransactionNamesTheCustomer fails when any transaction the fakes saw was audited as the
// customer: the audit trigger writes the transaction's user into every row.
func assertNoTransactionNamesTheCustomer(t *testing.T, r *rig, customerIDs ...string) {
	t.Helper()
	users := append(append([]any{}, r.tm.users...), r.runner.users...)
	require.NotEmpty(t, users)
	for _, u := range users {
		for _, c := range customerIDs {
			assert.NotEqual(t, c, u, "an audit row would name the customer")
		}
		assert.Equal(t, "system.customer-management", u)
	}
}

func TestAFailedAttemptNeverRunsAsTheDataSubject(t *testing.T) {
	own := func(id string) context.Context { return context.WithValue(ctx, domain.UserContextKey, id) }

	t.Run("journal append failure", func(t *testing.T) {
		r := newRig(t)
		id, err := r.svc.Record(own("cust-1"), "cust-1", "cust-1")
		require.NoError(t, err)
		r.journal.appendErr = errors.New("bucket unreachable")
		require.Error(t, r.svc.Process(own("cust-1"), id))
		require.Len(t, r.store.attempts, 1, "the failed attempt is recorded")
		assertNoTransactionNamesTheCustomer(t, r, "cust-1")
	})

	t.Run("ledger id does not open", func(t *testing.T) {
		r := newRig(t)
		id, err := r.svc.Record(own("cust-1"), "cust-1", "cust-1")
		require.NoError(t, err)
		r.store.rows[id].IDEncrypted = "garbage"
		require.ErrorContains(t, r.svc.Process(own("cust-1"), id), "does not open")
		require.Len(t, r.store.attempts, 1)
		assertNoTransactionNamesTheCustomer(t, r, "cust-1")
	})

	t.Run("party fan-out with a partial failure", func(t *testing.T) {
		r := newRig(t)
		r.repo.customers["cust-2"] = true
		// The party event of a self-service delete carries the customer's own id as its user.
		ctxParty := own("cust-1")
		var ids []string
		for _, c := range []string{"cust-1", "cust-2"} {
			id, err := r.svc.Record(ctxParty, c, "cust-1")
			require.NoError(t, err)
			ids = append(ids, id)
		}
		r.journal.failFor = "cust-2"
		require.NoError(t, r.svc.Process(ctxParty, ids[0]))
		require.Error(t, r.svc.Process(ctxParty, ids[1]))
		assert.Equal(t, []string{"cust-1"}, r.repo.deleted)
		require.Len(t, r.store.attempts, 1)
		assertNoTransactionNamesTheCustomer(t, r, "cust-1", "cust-2")

		// The worker converges the rest, still as the system user.
		r.journal.failFor = ""
		_, err := r.svc.RunPending(own("cust-2"))
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"cust-1", "cust-2"}, r.repo.deleted)
		assertNoTransactionNamesTheCustomer(t, r, "cust-1", "cust-2")
	})
}

// docs/interfaces/customer-erasure.json: counts is free-form per service, so a key this service has
// never heard of (party-management reports external_attachments_left) is accepted and the
// confirmation still counts as erased.
func TestConfirmationHandlerToleratesAnyCountsKey(t *testing.T) {
	r := newRig(t)
	id := r.record("cust-1")
	require.NoError(t, r.svc.Process(ctx, id))
	body := []byte(fmt.Sprintf(`{"customerRef":%q,"service":"quote","outcome":"erased","erasedAt":"2026-12-31T00:00:00Z","counts":{"external_attachments_left":2,"anything_new":7}}`,
		r.keys.CustomerRef("cust-1")))

	require.NoError(t, r.svc.ConfirmationHandler()(ctx, body))

	assert.Contains(t, r.store.rows[id].Confirmations, "quote")
}
