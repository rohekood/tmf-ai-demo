package nms_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/adapter/nms"
	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
)

// subject is an adapter under the contract of docs/interfaces/external/nms.md s.10, with the
// requests that make it answer each way. A new adapter (a vendor's) adds itself to
// TestNetworkContract and has to pass every rule: the use case relies on them, because the apply
// runs outside the transaction and two replicas can both apply the same command.
type subject struct {
	net    ports.Network
	tester ports.ServiceTester
	// ok is accepted and passes its test, refused is refused by the network, broken is accepted
	// but fails its test.
	ok, refused, broken domain.ActivationRequest
	// unreachable is the same adapter pointed at a closed port; nil when the adapter has no network.
	unreachable ports.Network
	// deadline is how long the unreachable adapter may take to answer.
	deadline time.Duration
	// held is how many configurations the provider holds; nil when it cannot tell.
	held func() int
}

func TestNetworkContract(t *testing.T) {
	t.Run("mock", func(t *testing.T) {
		m := nms.NewMock("REFUSE", "BREAK")
		spec := func(id string) domain.ActivationRequest { return req(id, "RFS_GPON") }
		runContract(t, subject{
			net: m, tester: m, ok: spec("so:1"), refused: spec("REFUSE:1"), broken: spec("BREAK:1"),
		})
	})
	t.Run("http", func(t *testing.T) {
		fake := newFakeNMS(t)
		a := newAdapter(t, fake.URL)
		spec := func(id string, c ...domain.Characteristic) domain.ActivationRequest {
			r := req(id, "RFS_GPON")
			r.Characteristics = c
			return r
		}
		runContract(t, subject{
			net: a, tester: a,
			ok:      spec("so:1", domain.Characteristic{Name: "vlan", Value: "100"}),
			refused: spec("so:2", domain.Characteristic{Name: "vlan", Value: "invalid"}),
			broken:  spec("so:3", domain.Characteristic{Name: "signal", Value: "bad"}),
			unreachable: func() ports.Network {
				closed := newFakeNMS(t)
				closed.Close()
				return newAdapterWith(t, closed.URL, func(c *nms.HTTPConfig) {
					c.ApplyTimeout, c.RollbackTimeout, c.Attempts = 300*time.Millisecond, 300*time.Millisecond, 2
				})
			}(),
			deadline: time.Second,
			held:     fake.held,
		})
	})
}

func runContract(t *testing.T, s subject) {
	ctx := context.Background()

	t.Run("1 apply is idempotent on the external id", func(t *testing.T) {
		before := 0
		if s.held != nil {
			before = s.held()
		}
		first, err := s.net.Apply(ctx, s.ok)
		require.NoError(t, err)
		require.NotEmpty(t, first)
		again, err := s.net.Apply(ctx, s.ok)
		require.NoError(t, err)
		assert.Equal(t, first, again, "the same external id gets the same reference")
		if s.held != nil {
			assert.Equal(t, before+1, s.held(), "the provider holds one configuration")
		}
	})

	t.Run("2 a refusal wraps ErrRejected with a reason", func(t *testing.T) {
		_, err := s.net.Apply(ctx, s.refused)
		require.ErrorIs(t, err, domain.ErrRejected)
		assert.NotEqual(t, domain.ErrRejected.Error(), err.Error(), "the refusal says why")
	})

	t.Run("3 an unreachable provider is a transient error within the deadline", func(t *testing.T) {
		if s.unreachable == nil {
			t.Skip("the adapter has no network")
		}
		start := time.Now()
		_, err := s.unreachable.Apply(ctx, s.ok)
		require.Error(t, err)
		assert.NotErrorIs(t, err, domain.ErrRejected, "retrying may help: it is not a refusal")
		assert.Less(t, time.Since(start), s.deadline)
		assert.NotErrorIs(t, s.unreachable.Rollback(ctx, "ref"), domain.ErrRejected)
	})

	t.Run("4 a test that ran and failed is a result, not an error", func(t *testing.T) {
		ref, err := s.net.Apply(ctx, s.ok)
		require.NoError(t, err)
		res, err := s.tester.Test(ctx, s.ok, ref)
		require.NoError(t, err)
		assert.True(t, res.Passed)
		assert.NotEmpty(t, res.Detail)

		ref, err = s.net.Apply(ctx, s.broken)
		require.NoError(t, err)
		res, err = s.tester.Test(ctx, s.broken, ref)
		require.NoError(t, err, "a failed test is not an error")
		assert.False(t, res.Passed)
	})

	t.Run("5 rollback is idempotent", func(t *testing.T) {
		ref, err := s.net.Apply(ctx, s.ok)
		require.NoError(t, err)
		require.NoError(t, s.net.Rollback(ctx, ref))
		require.NoError(t, s.net.Rollback(ctx, ref), "a configuration already taken back is a success")
		require.NoError(t, s.net.Rollback(ctx, "never-applied"), "so is one the provider does not know")
		if s.held != nil {
			assert.Equal(t, 1, s.held(), "only the configuration of the failing test is left")
		}
	})

	t.Run("6 a cancelled context returns promptly", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		start := time.Now()
		_, _ = s.net.Apply(cancelled, s.ok)
		_, _ = s.tester.Test(cancelled, s.ok, "ref")
		_ = s.net.Rollback(cancelled, "ref")
		assert.Less(t, time.Since(start), time.Second)
	})
}
