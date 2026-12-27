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

// HistoryStore is Credit Check's own credit-history store: the customer's start date and the
// defaults and arrears the platform recorded itself. Credit Check owns it. The outside credit
// agency is the Bureau, a separate port.
type HistoryStore interface {
	// Find returns the customer's credit history. A customer with no record has a clean one (the
	// zero domain.CreditHistory) and no error; an error means the store could not be read.
	Find(ctx context.Context, customerID string) (domain.CreditHistory, error)
}

// Bureau is the outside credit agency (docs/interfaces/external/credit-bureau.md). A production
// deployment runs a real provider's adapter; the stand-in is for tests and staging.
type Bureau interface {
	// Lookup returns the agency's report on the customer, with the arrears in q.Currency. A subject
	// the agency has no record of is not an error: it is the report with no defaults and no
	// arrears. Any failure (unreachable, timeout, throttled, malformed or invalid answer, subject
	// not matched, no consent) is a non-nil error, never a clean report: the use case refers the
	// order for review. The call must honour the context's deadline and cancellation.
	Lookup(ctx context.Context, q domain.BureauQuery) (domain.BureauReport, error)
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
