// Package gateway holds the payment gateway adapters. The only one is the in-process mock that
// stands in for a real provider.
package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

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

// Mock is a deterministic in-process stand-in for a payment gateway: no network, no state. The
// same request always gets the same answer and reference.
type Mock struct{}

// NewMock returns the mock gateway.
func NewMock() ports.Gateway { return Mock{} }

// Capture approves any amount up to DeclineAboveMinor except for DecliningMethod.
func (Mock) Capture(_ context.Context, req domain.CaptureRequest) (domain.GatewayResult, error) {
	sum := sha256.Sum256([]byte(req.AccountID + "\x00" + req.IdempotencyKey))
	res := domain.GatewayResult{Approved: true, Reference: "mock-" + hex.EncodeToString(sum[:8])}
	switch {
	case req.PaymentMethodID == DecliningMethod:
		res.Approved, res.DeclineReason = false, "payment method declined"
	case req.AmountMinor > DeclineAboveMinor:
		res.Approved, res.DeclineReason = false, "amount exceeds the gateway limit"
	}
	return res, nil
}
