package gatewaycontract_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports/gatewaycontract"
)

var fixture = gatewaycontract.Fixture{
	Approve: domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "k-ok", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 100},
	Decline: domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "k-no", PaymentMethodID: "pm-declined", Currency: "EUR", AmountMinor: 100},
	Refund:  domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "k-refund", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 250},
	OffSession: domain.CaptureRequest{AccountID: "a1", IdempotencyKey: "bill-1", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 300,
		BillID: "6f1c1d1e-0000-4000-8000-000000000001", OffSession: true},
}

// conforming is a gateway that follows the contract; each test overrides one behaviour.
type conforming struct {
	mu      map[string]domain.GatewayResult
	hashes  map[string]string
	capture func(context.Context, domain.CaptureRequest) (domain.GatewayResult, error)
	void    func(context.Context, string) error
	refund  func(context.Context, domain.RefundRequest) (domain.RefundResult, error)
	// captured is the amount of each reference, refunded the sum given back of it; answers and
	// rhashes remember the refund keys.
	captured map[string]int64
	refunded map[string]int64
	answers  map[string]domain.RefundResult
	rhashes  map[string]string
}

func newConforming() *conforming {
	return &conforming{mu: map[string]domain.GatewayResult{}, hashes: map[string]string{}, captured: map[string]int64{},
		refunded: map[string]int64{}, answers: map[string]domain.RefundResult{}, rhashes: map[string]string{}}
}

func (c *conforming) Refund(ctx context.Context, r domain.RefundRequest) (domain.RefundResult, error) {
	if c.refund != nil {
		return c.refund(ctx, r)
	}
	if err := ctx.Err(); err != nil {
		return domain.RefundResult{}, err
	}
	k := r.AccountID + "/" + r.IdempotencyKey
	if h, ok := c.rhashes[k]; ok {
		if h != r.Hash() {
			return domain.RefundResult{}, fmt.Errorf("gateway: %w", domain.ErrKeyReused)
		}
		return c.answers[k], nil
	}
	res := domain.RefundResult{Refunded: true, Reference: "rf-" + k}
	if c.refunded[r.PaymentReference]+r.AmountMinor > c.captured[r.PaymentReference] {
		res = domain.RefundResult{DeclineReason: "RefundExceedsCapture"}
	} else {
		c.refunded[r.PaymentReference] += r.AmountMinor
	}
	c.rhashes[k], c.answers[k] = r.Hash(), res
	return res, nil
}

func (c *conforming) Capture(ctx context.Context, r domain.CaptureRequest) (domain.GatewayResult, error) {
	if c.capture != nil {
		return c.capture(ctx, r)
	}
	if err := ctx.Err(); err != nil {
		return domain.GatewayResult{}, err
	}
	k := r.AccountID + "/" + r.IdempotencyKey
	if h, ok := c.hashes[k]; ok {
		if h != r.Hash() {
			return domain.GatewayResult{}, fmt.Errorf("gateway: %w", domain.ErrKeyReused)
		}
		return c.mu[k], nil
	}
	res := domain.GatewayResult{Approved: true, Reference: "ref-" + k}
	if r.PaymentMethodID == "pm-declined" {
		res = domain.GatewayResult{DeclineReason: "PaymentMethodDeclined", Reference: "ref-" + k}
	}
	c.hashes[k], c.mu[k] = r.Hash(), res
	c.captured[res.Reference] = r.AmountMinor
	return res, nil
}

func (c *conforming) Void(ctx context.Context, ref string) error {
	if c.void != nil {
		return c.void(ctx, ref)
	}
	return ctx.Err()
}

func violations(g *conforming) string {
	return strings.Join(gatewaycontract.Check(context.Background(), g, fixture), "\n")
}

func TestAConformingGatewayHasNoViolation(t *testing.T) {
	assert.Empty(t, violations(newConforming()))
	gatewaycontract.Run(t, newConforming(), fixture)
}

type recorder struct{ errs []string }

func (r *recorder) Helper()        {}
func (r *recorder) Error(a ...any) { r.errs = append(r.errs, fmt.Sprint(a...)) }

func TestRunReportsEveryViolation(t *testing.T) {
	r := &recorder{}
	g := newConforming()
	g.capture = func(context.Context, domain.CaptureRequest) (domain.GatewayResult, error) {
		return domain.GatewayResult{}, errors.New("down")
	}
	gatewaycontract.Run(r, g, fixture)
	assert.NotEmpty(t, r.errs)
}

// wrap answers like a conforming gateway except where over returns handled true; n counts the
// calls made with the same key and amount.
func wrap(over func(domain.CaptureRequest, int) (domain.GatewayResult, error, bool)) *conforming {
	inner, g := newConforming(), newConforming()
	calls := map[string]int{}
	g.capture = func(ctx context.Context, r domain.CaptureRequest) (domain.GatewayResult, error) {
		id := fmt.Sprint(r.IdempotencyKey, r.AmountMinor)
		calls[id]++
		if res, err, handled := over(r, calls[id]); handled {
			return res, err
		}
		return inner.Capture(ctx, r)
	}
	return g
}

// wrapRefund answers refunds like a conforming gateway except where over handles the call; n counts
// the calls made with the same key and amount.
func wrapRefund(over func(domain.RefundRequest, int) (domain.RefundResult, error, bool)) *conforming {
	inner, g := newConforming(), newConforming()
	calls := map[string]int{}
	g.capture = inner.Capture
	g.void = inner.void
	g.refund = func(ctx context.Context, r domain.RefundRequest) (domain.RefundResult, error) {
		id := fmt.Sprint(r.IdempotencyKey, r.AmountMinor)
		calls[id]++
		if res, err, handled := over(r, calls[id]); handled {
			return res, err
		}
		return inner.Refund(ctx, r)
	}
	return g
}

func TestEveryRefundViolationIsFound(t *testing.T) {
	refundKey := domain.RefundKeyFor("k-refund")
	full := func(r domain.RefundRequest) bool { return r.IdempotencyKey == refundKey && r.AmountMinor == 250 }
	for name, tc := range map[string]struct {
		g    *conforming
		want string
	}{
		"the refund capture is declined": {func() *conforming {
			g, inner := newConforming(), newConforming()
			g.capture = func(ctx context.Context, r domain.CaptureRequest) (domain.GatewayResult, error) {
				if r.IdempotencyKey == "k-refund" {
					return domain.GatewayResult{DeclineReason: "X"}, nil
				}
				return inner.Capture(ctx, r)
			}
			return g
		}(), "refund fixture's request must be approved"},
		"full refund fails": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{}, errors.New("x"), full(r)
		}), "in full failed"},
		"full refund declined": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{DeclineReason: "X"}, nil, full(r)
		}), "in full was declined"},
		"refund without reference": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{Refunded: true}, nil, full(r)
		}), "a refund needs the gateway's reference"},
		"refund with a reason": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{Refunded: true, Reference: "r", DeclineReason: "x"}, nil, full(r)
		}), "a refund has no decline reason"},
		"refund answer changes": {wrapRefund(func(r domain.RefundRequest, n int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{Refunded: true, Reference: fmt.Sprint("r", n)}, nil, full(r)
		}), "same refund key with the same request"},
		"refund key reuse accepted": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{Refunded: true, Reference: "r"}, nil, r.IdempotencyKey == refundKey && r.AmountMinor == 249
		}), "another request must be an error wrapping"},
		"refund beyond the capture fails": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{}, errors.New("x"), r.IdempotencyKey == refundKey+"-beyond"
		}), "beyond the capture is an answer"},
		"refund beyond the capture is approved": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{Refunded: true, Reference: "r"}, nil, r.IdempotencyKey == refundKey+"-beyond"
		}), "above the capture was approved"},
		"refund beyond the capture without reason": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{}, nil, r.IdempotencyKey == refundKey+"-beyond"
		}), "declined refund needs a decline reason"},
		"refund ignores cancellation": {wrapRefund(func(r domain.RefundRequest, _ int) (domain.RefundResult, error, bool) {
			return domain.RefundResult{Refunded: true, Reference: "r"}, nil, r.IdempotencyKey == "cancelled"
		}), "Refund must fail with the context's error"},
	} {
		t.Run(name, func(t *testing.T) { assert.Contains(t, violations(tc.g), tc.want) })
	}
}

func TestEveryViolationIsFound(t *testing.T) {
	ok := domain.GatewayResult{Approved: true, Reference: "r"}
	no := domain.GatewayResult{DeclineReason: "X", Reference: "r"}
	for name, tc := range map[string]struct {
		g    *conforming
		want string
	}{
		"approvable fails": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{}, errors.New("x"), r.IdempotencyKey == "k-ok"
		}), "approvable request failed"},
		"approvable declined": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return no, nil, r.IdempotencyKey == "k-ok"
		}), "was declined"},
		"no reference": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{Approved: true}, nil, r.IdempotencyKey == "k-ok"
		}), "needs the gateway's reference"},
		"approved with a reason": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{Approved: true, Reference: "r", DeclineReason: "x"}, nil, r.IdempotencyKey == "k-ok"
		}), "no decline reason"},
		"answer changes": {wrap(func(r domain.CaptureRequest, n int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{Approved: true, Reference: fmt.Sprint("r", n)}, nil, r.IdempotencyKey == "k-ok" && r.AmountMinor == 100
		}), "first answer"},
		"key reuse accepted": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return ok, nil, r.IdempotencyKey == "k-ok" && r.AmountMinor == 101
		}), "ErrKeyReused"},
		"key reuse is another error": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{}, errors.New("x"), r.IdempotencyKey == "k-ok" && r.AmountMinor == 101
		}), "ErrKeyReused"},
		"decline is an error": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{}, errors.New("x"), r.IdempotencyKey == "k-no"
		}), "not an error"},
		"decline approved": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return ok, nil, r.IdempotencyKey == "k-no"
		}), "was approved"},
		"decline without reason": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{Reference: "r"}, nil, r.IdempotencyKey == "k-no"
		}), "needs a decline reason"},
		"decline changes": {wrap(func(r domain.CaptureRequest, n int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{DeclineReason: fmt.Sprint("X", n)}, nil, r.IdempotencyKey == "k-no"
		}), "declined capture repeated"},
		"off-session capture fails": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{}, errors.New("x"), r.IdempotencyKey == "bill-1"
		}), "approvable off-session request failed"},
		"off-session capture declined": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return no, nil, r.IdempotencyKey == "bill-1"
		}), "off-session request was declined"},
		"off-session capture without reference": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{Approved: true}, nil, r.IdempotencyKey == "bill-1"
		}), "approved off-session capture needs the gateway's reference"},
		"off-session answer changes": {wrap(func(r domain.CaptureRequest, n int) (domain.GatewayResult, error, bool) {
			return domain.GatewayResult{Approved: true, Reference: fmt.Sprint("r", n)}, nil, r.IdempotencyKey == "bill-1"
		}), "same off-session key"},
		"void fails twice": {func() *conforming {
			g := newConforming()
			g.void = func(context.Context, string) error { return errors.New("x") }
			return g
		}(), "call 2 failed"},
		"void not idempotent": {func() *conforming {
			g, n := newConforming(), 0
			g.void = func(ctx context.Context, _ string) error {
				if n++; n == 2 {
					return errors.New("already voided")
				}
				return ctx.Err()
			}
			return g
		}(), "call 2 failed"},
		"capture ignores cancellation": {wrap(func(r domain.CaptureRequest, _ int) (domain.GatewayResult, error, bool) {
			return ok, nil, strings.HasSuffix(r.IdempotencyKey, "-cancelled")
		}), "Capture must fail"},
		"void ignores cancellation": {func() *conforming {
			g := newConforming()
			g.void = func(context.Context, string) error { return nil }
			return g
		}(), "Void must fail"},
	} {
		t.Run(name, func(t *testing.T) { assert.Contains(t, violations(tc.g), tc.want) })
	}
}

func TestTheOffSessionFixtureMustBeOffSession(t *testing.T) {
	f := fixture
	f.OffSession.OffSession = false
	out := strings.Join(gatewaycontract.Check(context.Background(), newConforming(), f), "\n")
	assert.Contains(t, out, "OffSession fixture request must have OffSession set")
}
