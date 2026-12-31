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
		Refund:  domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "k-refund", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 250},
		OffSession: domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "bill-1", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 300,
			BillID: "6f1c1d1e-0000-4000-8000-000000000001", OffSession: true},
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
	_, err = g.Refund(ctx, domain.RefundRequest{AccountID: "a1", IdempotencyKey: "r", PaymentReference: "mock-x", AmountMinor: 1})
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 0, g.Refunds())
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

func refundReq(ref string, minor int64) domain.RefundRequest {
	return domain.RefundRequest{AccountID: "a1", IdempotencyKey: "refund-1", PaymentReference: ref, Currency: "EUR", AmountMinor: minor, Reason: "OrderCancelled"}
}

func TestMockRefundGivesBackOnceAndHonoursItsKey(t *testing.T) {
	g := NewMock()
	ctx := context.Background()
	captured, err := g.Capture(ctx, req(1000, "pm-1"))
	require.NoError(t, err)

	first, err := g.Refund(ctx, refundReq(captured.Reference, 1000))
	require.NoError(t, err)
	assert.True(t, first.Refunded)
	assert.Regexp(t, `^mock-refund-[0-9a-f]{16}$`, first.Reference)
	again, err := g.Refund(ctx, refundReq(captured.Reference, 1000))
	require.NoError(t, err)
	assert.Equal(t, first, again, "a repeat of the key is answered from memory")
	assert.Equal(t, 1, g.Refunds(), "and refunds nothing more")

	_, err = g.Refund(ctx, refundReq(captured.Reference, 999))
	assert.ErrorIs(t, err, ErrKeyMismatch, "the key with another request is refused")
}

func TestMockRefundsSumToAtMostTheCapture(t *testing.T) {
	g := NewMock()
	ctx := context.Background()
	captured, _ := g.Capture(ctx, req(1000, "pm-1"))
	part := refundReq(captured.Reference, 600)
	part.IdempotencyKey = "part-1"
	res, err := g.Refund(ctx, part)
	require.NoError(t, err)
	assert.True(t, res.Refunded, "a partial refund is allowed")

	rest := refundReq(captured.Reference, 401)
	rest.IdempotencyKey = "part-2"
	res, err = g.Refund(ctx, rest)
	require.NoError(t, err, "a refusal is a result, not an error")
	assert.False(t, res.Refunded)
	assert.Equal(t, domain.DeclineRefundExceedsCapture, res.DeclineReason)
	again, _ := g.Refund(ctx, rest)
	assert.Equal(t, res, again, "the refusal is remembered under its key")
	assert.Equal(t, 1, g.Refunds())
}

func TestMockRefundOfAVoidedOrUnknownReference(t *testing.T) {
	g := NewMock()
	ctx := context.Background()
	captured, _ := g.Capture(ctx, req(1000, "pm-1"))
	require.NoError(t, g.Void(ctx, captured.Reference))
	res, err := g.Refund(ctx, refundReq(captured.Reference, 1000))
	require.NoError(t, err)
	assert.Equal(t, domain.RefundResult{DeclineReason: domain.DeclineRefundVoided}, res)

	unknown := refundReq("mock-unknown", 1)
	unknown.IdempotencyKey = "refund-unknown"
	_, err = g.Refund(ctx, unknown)
	require.Error(t, err, "a provider does not know the reference: an error, not a refusal")
	assert.Contains(t, err.Error(), "unknown payment reference")
}
