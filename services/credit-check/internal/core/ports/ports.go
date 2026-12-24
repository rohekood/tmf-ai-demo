// Package ports declares what the adapters need from the use cases, and the use cases from the
// adapters.
package ports

import (
	"context"

	"tmf/services/credit-check/internal/core/domain"
)

// AssessUseCase answers a credit check.
type AssessUseCase interface {
	// Assess looks the customer's credit history up and scores the request. An invalid request
	// fails with domain.ErrInvalidApplication.
	Assess(ctx context.Context, req domain.Request) (domain.Assessment, error)
}

// HistoryStore is the credit-history store, which stands in for an outside credit agency.
type HistoryStore interface {
	// Find returns the customer's credit history. A customer with no record has a clean one (the
	// zero domain.CreditHistory) and no error; an error means the store could not be read.
	Find(ctx context.Context, customerID string) (domain.CreditHistory, error)
}
