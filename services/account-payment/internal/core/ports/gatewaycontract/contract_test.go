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
}

// conforming is a gateway that follows the contract; each test overrides one behaviour.
type conforming struct {
	mu      map[string]domain.GatewayResult
	hashes  map[string]string
	capture func(context.Context, domain.CaptureRequest) (domain.GatewayResult, error)
	void    func(context.Context, string) error
}

func newConforming() *conforming {
	return &conforming{mu: map[string]domain.GatewayResult{}, hashes: map[string]string{}}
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
