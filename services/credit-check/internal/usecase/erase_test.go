package usecase_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/usecase"
)

var testKeys = func() *erasure.Keys {
	k, err := erasure.LoadConsumerKeys(func(n string) string {
		if n == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return k
}()

type fakeErasure struct {
	res domain.ErasureResult
	err error
	ids []string
}

// EraseCustomer reports the outcome of the rows it found unless the test sets one, as the store does
// for the first delivery of a customer.
func (f *fakeErasure) EraseCustomer(_ context.Context, id string) (domain.ErasureResult, error) {
	f.ids = append(f.ids, id)
	res := f.res
	if res.Outcome == "" {
		res.Outcome = res.RunOutcome()
	}
	return res, f.err
}

type fakeConfirmations struct {
	got []erasure.Confirmation
	err error
}

func (f *fakeConfirmations) Publish(_ context.Context, c erasure.Confirmation) error {
	f.got = append(f.got, c)
	return f.err
}

func TestEraseCustomer_OutcomeAndCounts(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		res  domain.ErasureResult
		want erasure.Outcome
	}{
		"deleted history": {domain.ErasureResult{HistoryDeleted: 1, AuditRows: 3}, erasure.OutcomeErased},
		"exemptions only": {domain.ErasureResult{Exemptions: 2}, erasure.OutcomeErased},
		"kept row":        {domain.ErasureResult{HistoryRetained: 1, Exemptions: 1}, erasure.OutcomeRetained},
		"nothing":         {domain.ErasureResult{AuditRows: 0}, erasure.OutcomeNothingFound},
		"audit rows only": {domain.ErasureResult{AuditRows: 4}, erasure.OutcomeNothingFound},
	} {
		t.Run(name, func(t *testing.T) {
			conf := &fakeConfirmations{}
			store := &fakeErasure{res: tc.res}
			uc := usecase.NewEraseCustomer(store, testKeys, conf, func() time.Time { return now })

			require.NoError(t, uc.EraseCustomer(context.Background(), "c-1"))

			assert.Equal(t, []string{"c-1"}, store.ids)
			require.Len(t, conf.got, 1)
			c := conf.got[0]
			assert.Equal(t, tc.want, c.Outcome)
			assert.Equal(t, "credit-check", c.Service)
			assert.Equal(t, testKeys.CustomerRef("c-1"), c.CustomerRef)
			assert.True(t, now.Equal(c.ErasedAt))
			assert.Equal(t, tc.res.AuditRows, c.Counts["audit.logged_actions"])
			assert.Equal(t, tc.res.HistoryRetained, c.Counts["credit_history_kept"])
		})
	}
}

func TestEraseCustomer_Failures(t *testing.T) {
	boom := errors.New("boom")
	conf := &fakeConfirmations{}
	err := usecase.NewEraseCustomer(&fakeErasure{err: boom}, testKeys, conf, time.Now).EraseCustomer(context.Background(), "c-1")
	require.ErrorIs(t, err, boom)
	assert.Empty(t, conf.got, "no confirmation for a failed erase")

	err = usecase.NewEraseCustomer(&fakeErasure{}, testKeys, &fakeConfirmations{err: boom}, time.Now).EraseCustomer(context.Background(), "c-1")
	require.ErrorIs(t, err, boom, "a lost confirmation is retried")

	err = usecase.NewEraseCustomer(&fakeErasure{}, testKeys, conf, time.Now).EraseCustomer(context.Background(), " ")
	require.Error(t, err, "a blank id builds no confirmation")
}

type fakeRetention struct {
	mu     sync.Mutex
	calls  int
	months int
	n      int64
	err    error
}

func (f *fakeRetention) PurgeRestricted(_ context.Context, months int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.months = months
	return f.n, f.err
}

func (f *fakeRetention) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestPurgeRestricted_Run(t *testing.T) {
	store := &fakeRetention{n: 2}
	require.NoError(t, usecase.NewPurgeRestricted(store, 24, slog.New(slog.DiscardHandler)).Run(context.Background()))
	assert.Equal(t, 24, store.months)

	store = &fakeRetention{}
	require.NoError(t, usecase.NewPurgeRestricted(store, 24, slog.New(slog.DiscardHandler)).Run(context.Background()))

	boom := errors.New("boom")
	err := usecase.NewPurgeRestricted(&fakeRetention{err: boom}, 24, slog.New(slog.DiscardHandler)).Run(context.Background())
	require.ErrorIs(t, err, boom)
}

func TestPurgeRestricted_RunEveryRepeatsAndStops(t *testing.T) {
	store := &fakeRetention{err: errors.New("db down")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		usecase.NewPurgeRestricted(store, 24, slog.New(slog.DiscardHandler)).RunEvery(ctx, 5*time.Millisecond)
		close(done)
	}()
	require.Eventually(t, func() bool { return store.Calls() >= 3 }, 5*time.Second, 5*time.Millisecond, "a failed run is tried again")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunEvery did not stop")
	}
}

// The erase and its confirmation use the canonical form of the id, whatever form the event carried.
func TestEraseCustomer_UsesTheCanonicalCustomerID(t *testing.T) {
	store, conf := &fakeErasure{res: domain.ErasureResult{HistoryDeleted: 1}}, &fakeConfirmations{}
	uc := usecase.NewEraseCustomer(store, testKeys, conf, time.Now)

	require.NoError(t, uc.EraseCustomer(context.Background(), "0A1B2C3D-0000-4000-8000-ABCDEF012345"))

	assert.Equal(t, []string{"0a1b2c3d-0000-4000-8000-abcdef012345"}, store.ids)
	require.Len(t, conf.got, 1)
	assert.Equal(t, testKeys.CustomerRef("0a1b2c3d-0000-4000-8000-abcdef012345"), conf.got[0].CustomerRef)
}

// A confirmation lost after the commit is published again on the redelivery, with the outcome of the
// first delivery: the store reports it from the tombstone ledger, although the redelivery itself
// deleted nothing. The outcome is the store's, never derived here from this run's counts.
func TestEraseCustomer_RedeliveryAfterALostConfirmationReportsTheFirstOutcome(t *testing.T) {
	boom := errors.New("broker down")
	store := &fakeErasure{res: domain.ErasureResult{Outcome: erasure.OutcomeErased}} // nothing deleted in this run
	conf := &fakeConfirmations{err: boom}
	uc := usecase.NewEraseCustomer(store, testKeys, conf, time.Now)

	require.ErrorIs(t, uc.EraseCustomer(context.Background(), "c-1"), boom, "the publish failed: the message is redelivered")
	conf.err = nil
	require.NoError(t, uc.EraseCustomer(context.Background(), "c-1"))

	require.Len(t, conf.got, 2)
	assert.Equal(t, erasure.OutcomeErased, conf.got[0].Outcome)
	assert.Equal(t, erasure.OutcomeErased, conf.got[1].Outcome, "not nothing_found")
}
