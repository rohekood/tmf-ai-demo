package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/usecase"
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

type fakeStore struct {
	res domain.ErasureResult
	err error
	ids []string
}

func (f *fakeStore) EraseCustomer(_ context.Context, id string) (domain.ErasureResult, error) {
	f.ids = append(f.ids, id)
	return f.res, f.err
}

type fakeConfirmations struct {
	got []erasure.Confirmation
	err error
}

func (f *fakeConfirmations) Publish(_ context.Context, c erasure.Confirmation) error {
	f.got = append(f.got, c)
	return f.err
}

const uuidID = "0F8FAD5B-D9CB-469F-A165-70867728950E"

// The outcome is erased when data was deleted, nothing_found otherwise (redacted audit rows alone
// are not a finding); the confirmation carries the ref, never the id, and the counts of every table.
func TestEraseCustomer_ConfirmsTheOutcome(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		res  domain.ErasureResult
		want erasure.Outcome
	}{
		"messages only":     {domain.ErasureResult{Messages: 1, AuditRows: 2}, erasure.OutcomeErased},
		"accounts only":     {domain.ErasureResult{Accounts: 1}, erasure.OutcomeErased},
		"accruals only":     {domain.ErasureResult{Accruals: 1}, erasure.OutcomeErased},
		"transactions only": {domain.ErasureResult{Transactions: 3}, erasure.OutcomeErased},
		"nothing":           {domain.ErasureResult{}, erasure.OutcomeNothingFound},
		"audit rows alone":  {domain.ErasureResult{AuditRows: 4}, erasure.OutcomeNothingFound},
	} {
		store, conf := &fakeStore{res: tc.res}, &fakeConfirmations{}
		uc := usecase.NewEraseCustomer(store, testKeys, conf, func() time.Time { return now })

		require.NoError(t, uc.EraseCustomer(context.Background(), uuidID), name)

		assert.Equal(t, []string{"0f8fad5b-d9cb-469f-a165-70867728950e"}, store.ids, "%s: the canonical id", name)
		require.Len(t, conf.got, 1, name)
		c := conf.got[0]
		assert.Equal(t, tc.want, c.Outcome, name)
		assert.Equal(t, usecase.ServiceName, c.Service, name)
		assert.Equal(t, testKeys.CustomerRef("0f8fad5b-d9cb-469f-a165-70867728950e"), c.CustomerRef, name)
		assert.Equal(t, now, c.ErasedAt, name)
		assert.Equal(t, map[string]int64{
			"communication_messages": tc.res.Messages, "loyalty_accounts": tc.res.Accounts,
			"loyalty_accruals": tc.res.Accruals, "loyalty_transactions": tc.res.Transactions,
			"audit.logged_actions": tc.res.AuditRows,
		}, c.Counts, name)
	}
}

func TestEraseCustomer_FailuresAreReturnedForRedelivery(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Now() }

	store := &fakeStore{err: errors.New("db down")}
	conf := &fakeConfirmations{}
	assert.EqualError(t, usecase.NewEraseCustomer(store, testKeys, conf, now).EraseCustomer(ctx, "c-1"), "db down")
	assert.Empty(t, conf.got, "no confirmation of an erase that did not commit")

	conf = &fakeConfirmations{err: errors.New("broker down")}
	assert.EqualError(t, usecase.NewEraseCustomer(&fakeStore{}, testKeys, conf, now).EraseCustomer(ctx, "c-1"), "broker down")

	// A blank time or an id the confirmation refuses is an error too (never a silent success).
	assert.Error(t, usecase.NewEraseCustomer(&fakeStore{}, testKeys, &fakeConfirmations{}, func() time.Time { return time.Time{} }).EraseCustomer(ctx, "c-1"))
}
