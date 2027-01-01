package usecase

import (
	"context"
	"log/slog"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// EraseAddress is the operator's erasure of one address by id (docs/ARCHITECTURE.md, "Erasure").
type EraseAddress struct {
	eraser ports.Eraser
	logger *slog.Logger
}

// NewEraseAddress wires the use case.
func NewEraseAddress(eraser ports.Eraser, logger *slog.Logger) *EraseAddress {
	return &EraseAddress{eraser: eraser, logger: logger}
}

// Run erases the address and what the service stored about it. It answers
// domain.ErrUnknownAddress when there was nothing to delete (never existed, expired and pruned, or
// erased already), so the operator's second call is a 404 with nothing changed. The log line holds
// counts, never an address or its id.
func (u *EraseAddress) Run(ctx context.Context, id string) (domain.Erased, error) {
	got, err := u.eraser.Erase(ctx, id)
	if err != nil {
		return domain.Erased{}, err
	}
	if got.None() {
		return got, domain.ErrUnknownAddress
	}
	u.logger.InfoContext(ctx, "address erased by operator",
		"addresses", got.Addresses, "validations", got.Validations, "checks", got.Checks)
	return got, nil
}
