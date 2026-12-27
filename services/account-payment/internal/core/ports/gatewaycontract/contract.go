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
