package erasure_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

func TestMayDeleteAndMayVoid(t *testing.T) {
	assert.NoError(t, erasure.MayDelete(erasure.StateCommitted))
	assert.ErrorIs(t, erasure.MayDelete(erasure.StateVoided), erasure.ErrRequestVoided)
	assert.ErrorIs(t, erasure.MayDelete(erasure.StateDeleted), erasure.ErrAlreadyDeleted)
	assert.ErrorIs(t, erasure.MayDelete(erasure.StateCompleted), erasure.ErrAlreadyDeleted)
	assert.ErrorIs(t, erasure.MayDelete("weird"), erasure.ErrUnknownState)

	assert.NoError(t, erasure.MayVoid(erasure.StateCommitted))
	assert.ErrorIs(t, erasure.MayVoid(erasure.StateDeleted), erasure.ErrDeleteCommitted)
	assert.ErrorIs(t, erasure.MayVoid(erasure.StateCompleted), erasure.ErrDeleteCommitted)
	assert.ErrorIs(t, erasure.MayVoid(erasure.StateVoided), erasure.ErrRequestVoided)
	assert.ErrorIs(t, erasure.MayVoid(""), erasure.ErrUnknownState)
}

// fakeDB is a state table with one row lock per request, so concurrent transactions serialise as
// SELECT ... FOR UPDATE does.
type fakeDB struct {
	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	states   map[string]erasure.State
	lockErr  error
	setErr   error
	failTx   bool
	rolledBk int
}

func newFakeDB(state erasure.State) *fakeDB {
	return &fakeDB{locks: map[string]*sync.Mutex{}, states: map[string]erasure.State{"req-1": state}}
}

type fakeTx struct {
	db   *fakeDB
	held []*sync.Mutex
	next map[string]erasure.State
}

func (d *fakeDB) InTx(ctx context.Context, fn func(context.Context, erasure.StateTx) error) error {
	tx := &fakeTx{db: d, next: map[string]erasure.State{}}
	err := fn(ctx, tx)
	if err == nil && !d.failTx {
		d.mu.Lock()
		for k, v := range tx.next {
			d.states[k] = v
		}
		d.mu.Unlock()
	} else {
		d.rolledBk++
	}
	for _, l := range tx.held {
		l.Unlock()
	}
	if err == nil && d.failTx {
		return errors.New("commit failed")
	}
	return err
}

func (tx *fakeTx) LockState(_ context.Context, id string) (erasure.State, error) {
	if tx.db.lockErr != nil {
		return "", tx.db.lockErr
	}
	tx.db.mu.Lock()
	l, ok := tx.db.locks[id]
	if !ok {
		l = &sync.Mutex{}
		tx.db.locks[id] = l
	}
	tx.db.mu.Unlock()
	l.Lock()
	tx.held = append(tx.held, l)
	tx.db.mu.Lock()
	defer tx.db.mu.Unlock()
	return tx.db.states[id], nil
}

func (tx *fakeTx) SetState(_ context.Context, id string, s erasure.State) error {
	if tx.db.setErr != nil {
		return tx.db.setErr
	}
	tx.next[id] = s
	return nil
}

func TestGuardedDeleteDeletesACommittedRequestAndMarksItDeleted(t *testing.T) {
	db := newFakeDB(erasure.StateCommitted)
	deleted := 0
	require.NoError(t, erasure.GuardedDelete(context.Background(), db, "req-1", func(context.Context) error { deleted++; return nil }))
	assert.Equal(t, 1, deleted)
	assert.Equal(t, erasure.StateDeleted, db.states["req-1"])
}

func TestGuardedDeleteDoesNothingForAVoidedOrDeletedRequest(t *testing.T) {
	for state, want := range map[erasure.State]error{
		erasure.StateVoided: erasure.ErrRequestVoided, erasure.StateDeleted: erasure.ErrAlreadyDeleted, erasure.StateCompleted: erasure.ErrAlreadyDeleted,
	} {
		db := newFakeDB(state)
		err := erasure.GuardedDelete(context.Background(), db, "req-1", func(context.Context) error {
			t.Fatalf("the delete ran for a %s request", state)
			return nil
		})
		assert.ErrorIs(t, err, want, string(state))
		assert.Equal(t, state, db.states["req-1"])
	}
}

func TestGuardedDeletePropagatesFailuresAndLeavesTheStateAlone(t *testing.T) {
	boom := errors.New("boom")
	db := newFakeDB(erasure.StateCommitted)
	assert.ErrorIs(t, erasure.GuardedDelete(context.Background(), db, "req-1", func(context.Context) error { return boom }), boom)
	assert.Equal(t, erasure.StateCommitted, db.states["req-1"], "a failed delete is retried")

	db.setErr = boom
	assert.ErrorIs(t, erasure.GuardedDelete(context.Background(), db, "req-1", func(context.Context) error { return nil }), boom)

	db = newFakeDB(erasure.StateCommitted)
	db.lockErr = boom
	assert.ErrorIs(t, erasure.GuardedDelete(context.Background(), db, "req-1", func(context.Context) error { return nil }), boom)
}

func TestGuardedVoidVoidsACommittedRequest(t *testing.T) {
	db := newFakeDB(erasure.StateCommitted)
	appended := 0
	require.NoError(t, erasure.GuardedVoid(context.Background(), db, "req-1", func(context.Context) error { appended++; return nil }))
	assert.Equal(t, 1, appended)
	assert.Equal(t, erasure.StateVoided, db.states["req-1"])
}

func TestGuardedVoidIsRefusedOnceTheDeleteCommitted(t *testing.T) {
	for _, state := range []erasure.State{erasure.StateDeleted, erasure.StateCompleted} {
		db := newFakeDB(state)
		err := erasure.GuardedVoid(context.Background(), db, "req-1", func(context.Context) error {
			t.Fatalf("a void entry was appended for a %s request", state)
			return nil
		})
		assert.ErrorIs(t, err, erasure.ErrDeleteCommitted, string(state))
		assert.Equal(t, state, db.states["req-1"])
	}
	err := erasure.GuardedVoid(context.Background(), newFakeDB(erasure.StateVoided), "req-1", func(context.Context) error { return nil })
	assert.ErrorIs(t, err, erasure.ErrRequestVoided)
}

func TestGuardedVoidKeepsTheRequestCommittedWhenTheAppendFails(t *testing.T) {
	boom := errors.New("bucket down")
	db := newFakeDB(erasure.StateCommitted)
	assert.ErrorIs(t, erasure.GuardedVoid(context.Background(), db, "req-1", func(context.Context) error { return boom }), boom)
	assert.Equal(t, erasure.StateCommitted, db.states["req-1"])

	db.setErr = boom
	assert.ErrorIs(t, erasure.GuardedVoid(context.Background(), db, "req-1", func(context.Context) error { return nil }), boom)

	db = newFakeDB(erasure.StateCommitted)
	db.lockErr = boom
	assert.ErrorIs(t, erasure.GuardedVoid(context.Background(), db, "req-1", func(context.Context) error { return nil }), boom)
}

// A void and a retry racing for the same request: whichever takes the row lock first wins, and the
// other sees the result. Never both.
func TestVoidAndDeleteRaceHasOneWinner(t *testing.T) {
	for range 200 {
		db := newFakeDB(erasure.StateCommitted)
		var deleted, voided int
		var wg sync.WaitGroup
		var delErr, voidErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			delErr = erasure.GuardedDelete(context.Background(), db, "req-1", func(context.Context) error { deleted++; return nil })
		}()
		go func() {
			defer wg.Done()
			voidErr = erasure.GuardedVoid(context.Background(), db, "req-1", func(context.Context) error { voided++; return nil })
		}()
		wg.Wait()
		require.Equal(t, 1, deleted+voided, "exactly one of delete and void ran")
		if deleted == 1 {
			assert.ErrorIs(t, voidErr, erasure.ErrDeleteCommitted)
			assert.NoError(t, delErr)
			assert.Equal(t, erasure.StateDeleted, db.states["req-1"])
		} else {
			assert.ErrorIs(t, delErr, erasure.ErrRequestVoided)
			assert.NoError(t, voidErr)
			assert.Equal(t, erasure.StateVoided, db.states["req-1"])
		}
	}
}
