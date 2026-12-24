package gateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
)

func req(minor int64, method string) domain.CaptureRequest {
	return domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "k1", PaymentMethodID: method, Currency: "EUR", AmountMinor: minor}
}

func TestMockApprovesUpToTheThreshold(t *testing.T) {
	for _, minor := range []int64{1, 99999, DeclineAboveMinor} {
		g := NewMock()
		res, err := g.Capture(context.Background(), req(minor, "pm-1"))
		require.NoError(t, err)
		assert.True(t, res.Approved, minor)
		assert.Empty(t, res.DeclineReason)
		assert.Regexp(t, `^mock-[0-9a-f]{16}$`, res.Reference)
	}
}

func TestMockDeclinesAboveTheThresholdAndForTheDecliningMethod(t *testing.T) {
	g := NewMock()
	res, err := g.Capture(context.Background(), req(DeclineAboveMinor+1, "pm-1"))
	require.NoError(t, err)
	assert.False(t, res.Approved)
	assert.Equal(t, "amount exceeds the gateway limit", res.DeclineReason)
	assert.NotEmpty(t, res.Reference, "a declined capture still has a gateway reference")

	res, err = NewMock().Capture(context.Background(), req(100, DecliningMethod))
	require.NoError(t, err)
	assert.False(t, res.Approved)
	assert.Equal(t, "payment method declined", res.DeclineReason)
}

func TestMockReferenceIsStablePerRequest(t *testing.T) {
	g := NewMock()
	a, _ := g.Capture(context.Background(), req(100, "pm-1"))
	b, _ := g.Capture(context.Background(), req(100, "pm-1"))
	assert.Equal(t, a, b, "the mock is deterministic: the same request, the same answer")

	other := req(100, "pm-1")
	other.IdempotencyKey = "k2"
	c, _ := g.Capture(context.Background(), other)
	assert.NotEqual(t, a.Reference, c.Reference)
}

func TestMockHonoursTheIdempotencyKey(t *testing.T) {
	g := NewMock()
	first, err := g.Capture(context.Background(), req(100, "pm-1"))
	require.NoError(t, err)
	again, err := g.Capture(context.Background(), req(100, "pm-1"))
	require.NoError(t, err)
	assert.Equal(t, first, again)
	assert.Equal(t, 1, g.Captures(), "a repeated key is answered, not captured again")

	_, err = g.Capture(context.Background(), req(200, "pm-1"))
	assert.ErrorIs(t, err, ErrKeyMismatch, "the same key with another request is refused")
	assert.Equal(t, 1, g.Captures())

	otherAccount := req(100, "pm-1")
	otherAccount.AccountID = "a2"
	_, err = g.Capture(context.Background(), otherAccount)
	require.NoError(t, err)
	assert.Equal(t, 2, g.Captures(), "keys are scoped per account")
}
