package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/usecase"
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

func (f *fakeErasure) EraseCustomer(_ context.Context, id string) (domain.ErasureResult, error) {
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

// The outcome is erased when an agreement was anonymised, nothing_found otherwise (redacted audit
// rows alone are not a finding); the confirmation carries the ref, never the id.
func TestEraseCustomer_ConfirmsTheOutcome(t *testing.T) {
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		res  domain.ErasureResult
		want erasure.Outcome
	}{
		"anonymised":      {domain.ErasureResult{Agreements: 2, AuditRows: 5}, erasure.OutcomeErased},
		"nothing":         {domain.ErasureResult{}, erasure.OutcomeNothingFound},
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
			assert.Equal(t, "agreement", c.Service)
			assert.Equal(t, testKeys.CustomerRef("c-1"), c.CustomerRef)
			assert.True(t, now.Equal(c.ErasedAt))
			assert.Equal(t, tc.res.Agreements, c.Counts["agreements"])
			assert.Equal(t, tc.res.AuditRows, c.Counts["audit.logged_actions"])
		})
	}
}

// A failed erase confirms nothing; a failed publish is returned, so the message is redelivered and
// the idempotent erase confirms again; a blank id builds no confirmation.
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

// The erase and its confirmation use the canonical form of the id, whatever form the event carried.
func TestEraseCustomer_UsesTheCanonicalCustomerID(t *testing.T) {
	store, conf := &fakeErasure{res: domain.ErasureResult{Agreements: 1}}, &fakeConfirmations{}
	uc := usecase.NewEraseCustomer(store, testKeys, conf, time.Now)

	require.NoError(t, uc.EraseCustomer(context.Background(), "0A1B2C3D-0000-4000-8000-ABCDEF012345"))

	assert.Equal(t, []string{"0a1b2c3d-0000-4000-8000-abcdef012345"}, store.ids)
	require.Len(t, conf.got, 1)
	assert.Equal(t, testKeys.CustomerRef("0a1b2c3d-0000-4000-8000-abcdef012345"), conf.got[0].CustomerRef)
}
