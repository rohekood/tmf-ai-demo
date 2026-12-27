// Package gateway holds the payment gateway adapters. The only one is the in-process mock that
// stands in for a real provider (test and staging only; the contract is
// docs/interfaces/external/payment-gateway.md, checked by ports/gatewaycontract).
package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"

	"tmf/pkg/paymenttoken"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

const (
	// DeclineAboveMinor is the largest amount the mock captures, 1000.00 in the minor unit: the
	// same limit services/pocv's mock-billing authorises up to.
	DeclineAboveMinor int64 = 100000
	// DecliningMethod is the payment method id the mock always refuses, so a client can make a
	// decline happen with a small amount.
	DecliningMethod = "pm-declined"
)

// ErrKeyMismatch is what the mock answers when an idempotency key comes again with another
// request, as a real provider refuses it. It wraps domain.ErrKeyReused, so a caller maps it as it
// maps a key reused against a stored payment (422 idempotencyKeyReused), not as a gateway failure.
var ErrKeyMismatch = fmt.Errorf("gateway: %w", domain.ErrKeyReused)

// Mock is a deterministic in-process stand-in for a payment gateway: no network. Like a real
// provider it honours the idempotency key (account id and Idempotency-Key): the first capture of
// a key is performed and remembered, a repeat of the same request gets the remembered answer
// without capturing again, and the same key with another request is ErrKeyMismatch. This is what
// makes it safe to repeat a capture whose payment row was lost to a failed commit.
//
// The dedupe is per process: replicas and restarts do not share it (a real provider dedupes
// server-side, which is what makes the guarantee hold across them), and the seen map is never
// pruned, which is fine for a mock.
type Mock struct {
	mu       sync.Mutex
	seen     map[string]seen
	captures int
	voided   map[string]bool
}

type seen struct {
	hash string
	res  domain.GatewayResult
}

// NewMock returns the mock gateway.
func NewMock() *Mock { return &Mock{seen: map[string]seen{}, voided: map[string]bool{}} }

var _ ports.Gateway = (*Mock)(nil)

// Captures is how many captures the mock performed: a repeated key is not one more.
func (m *Mock) Captures() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.captures
}

// Capture, like every port call, fails with the context's error once it is done. It approves any amount up to DeclineAboveMinor except for DecliningMethod.
func (m *Mock) Capture(ctx context.Context, req domain.CaptureRequest) (domain.GatewayResult, error) {
	if err := ctx.Err(); err != nil {
		return domain.GatewayResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sum := sha256.Sum256([]byte(req.AccountID + "\x00" + req.IdempotencyKey))
	k := hex.EncodeToString(sum[:])
	if s, ok := m.seen[k]; ok {
		if s.hash != req.Hash() {
			return domain.GatewayResult{}, ErrKeyMismatch
		}
		return s.res, nil
	}
	res := domain.GatewayResult{Approved: true, Reference: "mock-" + k[:16]}
	switch {
	case req.PaymentMethodID == DecliningMethod:
		res.Approved, res.DeclineReason = false, domain.DeclineMethodDeclined
	case req.AmountMinor > DeclineAboveMinor:
		res.Approved, res.DeclineReason = false, domain.DeclineAboveThreshold
	}
	m.seen[k] = seen{hash: req.Hash(), res: res}
	m.captures++
	// The method is the provider's token for the customer's card: masked, like every log of it.
	slog.InfoContext(ctx, "mock gateway capture", "paymentMethod", paymenttoken.Mask(req.PaymentMethodID),
		"currency", req.Currency, "approved", res.Approved, "declineReason", res.DeclineReason)
	return res, nil
}

// Voids is how many references the mock gave back: a repeated void of one reference is not one more.
func (m *Mock) Voids() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.voided)
}

// Void gives back the capture with the reference. It is idempotent: the mock remembers the
// reference, so a repeat changes nothing.
func (m *Mock) Void(ctx context.Context, reference string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.voided[reference] = true
	return nil
}
