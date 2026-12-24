// Package ports declares what the adapters need from the use cases.
package ports

import (
	"context"

	"tmf/services/credit-check/internal/core/domain"
)

// AssessUseCase answers a credit check.
type AssessUseCase interface {
	// Assess scores the application. An invalid application fails with domain.ErrInvalidApplication.
	Assess(ctx context.Context, app domain.Application) (domain.Assessment, error)
}
