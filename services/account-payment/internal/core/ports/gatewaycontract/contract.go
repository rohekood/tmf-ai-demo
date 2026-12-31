// Package gatewaycontract is the contract test of ports.Gateway: the behaviour
// docs/interfaces/external/payment-gateway.md requires of every adapter, as a check any adapter's
// tests can run. The mock passes it in internal/adapter/gateway, and a real provider's adapter must
// pass it too, against the provider's sandbox in staging, with a fixture of requests the sandbox
// is known to approve and to decline.
package gatewaycontract

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

// Fixture names two capture requests the provider under test is known to answer in a certain way.
// Both must be valid (domain.CaptureRequest.Validate) and carry idempotency keys the provider has
// not seen, so a rerun against a sandbox that keeps its keys needs a fresh fixture. Their keys
// must differ.
type Fixture struct {
	// Approve is a request the provider captures.
	Approve domain.CaptureRequest
	// Decline is a request the provider refuses (a refusal is an answer, not an error).
	Decline domain.CaptureRequest
	// Refund is a second request the provider captures, with a key of its own: the check refunds
	// its capture, so the captures of the other checks stay untouched.
	Refund domain.CaptureRequest
	// OffSession is a third approvable request with a key of its own, made without the customer
	// present (OffSession true): the collection of a bill with the payment method on file. It must
	// carry a method the provider accepts for a merchant-initiated charge.
	OffSession domain.CaptureRequest
}

// Check runs the contract against g and returns every violation, none when g conforms.
func Check(ctx context.Context, g ports.Gateway, f Fixture) []string {
	var v []string
	add := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }

	approved, err := g.Capture(ctx, f.Approve)
	switch {
	case err != nil:
		add("Capture of an approvable request failed: %v", err)
	case !approved.Approved:
		add("Capture of an approvable request was declined (reason %q)", approved.DeclineReason)
	case approved.Reference == "":
		add("an approved capture needs the gateway's reference")
	case approved.DeclineReason != "":
		add("an approved capture has no decline reason, got %q", approved.DeclineReason)
	}

	if again, err := g.Capture(ctx, f.Approve); err != nil || !reflect.DeepEqual(again, approved) {
		add("the same key with the same request must give the first answer: %+v, %v then %+v", approved, err, again)
	}

	other := f.Approve
	other.AmountMinor++
	if _, err := g.Capture(ctx, other); !errors.Is(err, domain.ErrKeyReused) {
		add("the same key with another request must be an error wrapping domain.ErrKeyReused, got %v", err)
	}

	declined, err := g.Capture(ctx, f.Decline)
	switch {
	case err != nil:
		add("a refusal is an answer, not an error: %v", err)
	case declined.Approved:
		add("Capture of a declinable request was approved")
	case declined.DeclineReason == "":
		add("a declined capture needs a decline reason")
	}
	if again, err := g.Capture(ctx, f.Decline); err != nil || !reflect.DeepEqual(again, declined) {
		add("a declined capture repeated with its key must give the first answer: %+v, %v then %+v", declined, err, again)
	}

	for i := 1; i <= 2; i++ {
		if err := g.Void(ctx, approved.Reference); err != nil {
			add("Void of an approved capture must be idempotent, call %d failed: %v", i, err)
		}
	}

	v = append(v, checkOffSession(ctx, g, f.OffSession)...)
	v = append(v, checkRefund(ctx, g, f.Refund)...)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	fresh := f.Approve
	fresh.IdempotencyKey += "-cancelled"
	if _, err := g.Capture(cancelled, fresh); !errors.Is(err, context.Canceled) {
		add("Capture must fail with the context's error when the context is cancelled, got %v", err)
	}
	if err := g.Void(cancelled, approved.Reference); !errors.Is(err, context.Canceled) {
		add("Void must fail with the context's error when the context is cancelled, got %v", err)
	}
	if _, err := g.Refund(cancelled, domain.RefundRequest{AccountID: f.Refund.AccountID, IdempotencyKey: "cancelled",
		PaymentReference: approved.Reference, Currency: f.Refund.Currency, AmountMinor: 1}); !errors.Is(err, context.Canceled) {
		add("Refund must fail with the context's error when the context is cancelled, got %v", err)
	}
	return v
}

// checkOffSession captures the off-session request: a merchant-initiated charge of a stored method
// is approved like any capture (with a reference, no decline reason) and, repeated with its key,
// answers the first time's result without charging again, which is what makes a bill's collection
// safe to retry.
func checkOffSession(ctx context.Context, g ports.Gateway, req domain.CaptureRequest) []string {
	var v []string
	add := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }
	if !req.OffSession {
		add("the OffSession fixture request must have OffSession set")
	}
	first, err := g.Capture(ctx, req)
	switch {
	case err != nil:
		add("Capture of an approvable off-session request failed: %v", err)
		return v
	case !first.Approved:
		add("Capture of an approvable off-session request was declined (reason %q)", first.DeclineReason)
	case first.Reference == "":
		add("an approved off-session capture needs the gateway's reference")
	}
	if again, err := g.Capture(ctx, req); err != nil || !reflect.DeepEqual(again, first) {
		add("the same off-session key with the same request must give the first answer: %+v, %v then %+v", first, err, again)
	}
	return v
}

// checkRefund captures the Refund request and refunds it: in full, idempotently on the refund's own
// key, with another request under that key refused, and with a further refund beyond the capture
// declined as a result (the refunds of one capture must not sum to more than it took).
func checkRefund(ctx context.Context, g ports.Gateway, captureReq domain.CaptureRequest) []string {
	var v []string
	add := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }

	captured, err := g.Capture(ctx, captureReq)
	if err != nil || !captured.Approved || captured.Reference == "" {
		add("Capture of the refund fixture's request must be approved with a reference: %+v, %v", captured, err)
		return v
	}
	req := domain.RefundRequest{
		AccountID: captureReq.AccountID, IdempotencyKey: domain.RefundKeyFor(captureReq.IdempotencyKey),
		PaymentReference: captured.Reference, Currency: captureReq.Currency, AmountMinor: captureReq.AmountMinor,
		Reason: domain.RefundReasonOrderCancelled,
	}
	refunded, err := g.Refund(ctx, req)
	switch {
	case err != nil:
		add("Refund of a captured payment in full failed: %v", err)
	case !refunded.Refunded:
		add("Refund of a captured payment in full was declined (reason %q)", refunded.DeclineReason)
	case refunded.Reference == "":
		add("a refund needs the gateway's reference")
	case refunded.DeclineReason != "":
		add("a refund has no decline reason, got %q", refunded.DeclineReason)
	}
	if again, err := g.Refund(ctx, req); err != nil || !reflect.DeepEqual(again, refunded) {
		add("the same refund key with the same request must give the first answer: %+v, %v then %+v", refunded, err, again)
	}
	other := req
	other.AmountMinor--
	if _, err := g.Refund(ctx, other); !errors.Is(err, domain.ErrKeyReused) {
		add("the same refund key with another request must be an error wrapping domain.ErrKeyReused, got %v", err)
	}
	beyond := req
	beyond.IdempotencyKey += "-beyond"
	beyond.AmountMinor = 1
	over, err := g.Refund(ctx, beyond)
	switch {
	case err != nil:
		add("a refund beyond the capture is an answer, not an error: %v", err)
	case over.Refunded:
		add("a refund that takes the refunds above the capture was approved")
	case over.DeclineReason == "":
		add("a declined refund needs a decline reason")
	}
	return v
}

// Reporter is the part of *testing.T Run needs.
type Reporter interface {
	Helper()
	Error(args ...any)
}

// Run reports every violation Check finds to t, which a *testing.T fails on.
func Run(t Reporter, g ports.Gateway, f Fixture) {
	t.Helper()
	for _, msg := range Check(context.Background(), g, f) {
		t.Error(msg)
	}
}
