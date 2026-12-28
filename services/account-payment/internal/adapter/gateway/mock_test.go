package gateway

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports/gatewaycontract"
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
	assert.Equal(t, domain.DeclineAboveThreshold, res.DeclineReason)
	assert.NotEmpty(t, res.Reference, "a declined capture still has a gateway reference")

	res, err = NewMock().Capture(context.Background(), req(100, DecliningMethod))
	require.NoError(t, err)
	assert.False(t, res.Approved)
	assert.Equal(t, domain.DeclineMethodDeclined, res.DeclineReason)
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
	assert.ErrorIs(t, err, domain.ErrKeyReused)
	assert.Equal(t, 1, g.Captures())

	otherAccount := req(100, "pm-1")
	otherAccount.AccountID = "a2"
	_, err = g.Capture(context.Background(), otherAccount)
	require.NoError(t, err)
	assert.Equal(t, 2, g.Captures(), "keys are scoped per account")
}

func TestMockIsSafeForConcurrentUse(t *testing.T) {
	g := NewMock()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := req(100, "pm-1")
			r.IdempotencyKey = fmt.Sprintf("k%d", i%5)
			_, err := g.Capture(context.Background(), r)
			assert.NoError(t, err)
			_ = g.Captures()
		}(i)
	}
	wg.Wait()
	assert.Equal(t, 5, g.Captures(), "one capture per distinct key however many racers")
}

func TestMockVoidIsIdempotent(t *testing.T) {
	g := NewMock()
	res, err := g.Capture(context.Background(), req(100, "pm-1"))
	require.NoError(t, err)
	require.NoError(t, g.Void(context.Background(), res.Reference))
	require.NoError(t, g.Void(context.Background(), res.Reference))
	assert.Equal(t, 1, g.Voids(), "a reference is given back once however often it is voided")
	require.NoError(t, g.Void(context.Background(), "mock-other"))
	assert.Equal(t, 2, g.Voids())
}

func TestMockPassesTheGatewayContract(t *testing.T) {
	gatewaycontract.Run(t, NewMock(), gatewaycontract.Fixture{
		Approve: domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "k-ok", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 100},
		Decline: domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "k-no", PaymentMethodID: DecliningMethod, Currency: "EUR", AmountMinor: 100},
	})
}

func TestMockHonoursACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g := NewMock()
	_, err := g.Capture(ctx, req(100, "pm-1"))
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, g.Captures(), "nothing is captured for a cancelled call")
	assert.ErrorIs(t, g.Void(ctx, "mock-x"), context.Canceled)
	assert.Equal(t, 0, g.Voids())
}

// The mock stands where a provider adapter stands, so it is where the platform's logs show which
// method a capture used: masked, never whole (payment-gateway.md section 9).
func TestMockLogsTheMethodMaskedNeverWhole(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	const token = "tok_mock_visa_4242"
	g := NewMock()
	_, err := g.Capture(context.Background(), req(100, token))
	require.NoError(t, err)
	_, err = g.Capture(context.Background(), req(100, token)) // a repeat: answered from memory, not logged again
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "mock gateway capture")
	assert.Contains(t, out, "paymentMethod=tok_***4242")
	assert.NotContains(t, out, token)
	assert.Equal(t, 1, strings.Count(out, "mock gateway capture"))
	assert.NotContains(t, out, "a1", "no account id beside the method")
}
