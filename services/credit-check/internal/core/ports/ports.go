// Package ports declares what the adapters need from the use cases, and the use cases from the
// adapters.
package ports

import (
	"context"
	"time"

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

// CustomerSinceStore records where a customer's tenure counts from, learned from the customer
// events (the customer's start date).
type CustomerSinceStore interface {
	// RecordCustomerSince notes that the customer has been known since the given time. It creates
	// the customer's credit-history row when there is none and never moves an earlier date later
	// (the earliest date wins), so it is idempotent and safe to redeliver or reorder. Defaults and
	// arrears are left untouched.
	RecordCustomerSince(ctx context.Context, customerID string, since time.Time) error
}

// CustomerEventUseCase learns from the events of Customer Management.
type CustomerEventUseCase interface {
	// RecordCustomerSince records the date the customer's tenure counts from. A blank customer id
	// or a zero date fails with domain.ErrInvalidCustomerEvent.
	RecordCustomerSince(ctx context.Context, customerID string, since time.Time) error
}
