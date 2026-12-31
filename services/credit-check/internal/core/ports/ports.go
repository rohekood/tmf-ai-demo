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

// ExemptionStore is Credit Check's own store of credit exemptions (the credit_exemptions table):
// customers approved without scoring, managed through the admin API. Writes name the acting
// operator (the token's subject), which the store records as the audit user.
type ExemptionStore interface {
	// ActiveFor returns the customer's exemptions that are not revoked (the caller decides which
	// are in their window and currency: domain.Exemption.Covers). An error means the store could
	// not be read.
	ActiveFor(ctx context.Context, customerID string) ([]domain.Exemption, error)
	// List returns one page of exemptions, newest first, revoked and expired ones included unless
	// q filters them out, with the number of exemptions that match q's filters whatever the page
	// (the count and the page use the same predicates).
	List(ctx context.Context, q ExemptionQuery) (page []domain.Exemption, total int, err error)
	// Create stores a validated exemption and returns it with its id.
	Create(ctx context.Context, actor string, e domain.Exemption) (domain.Exemption, error)
	// Revoke withdraws the exemption, recording actor and the time. Revoking one already revoked
	// changes nothing and returns it. An unknown id is domain.ErrExemptionNotFound.
	Revoke(ctx context.Context, actor, id string, at time.Time) (domain.Exemption, error)
}

// ExemptionAdminUseCase is what the admin API does with exemptions.
type ExemptionAdminUseCase interface {
	// Grant validates and stores an exemption granted by actor. An invalid one fails with
	// domain.ErrInvalidExemption.
	Grant(ctx context.Context, actor string, g ExemptionGrant) (domain.Exemption, error)
	// Revoke withdraws an exemption (domain.ErrExemptionNotFound for an unknown id).
	Revoke(ctx context.Context, actor, id string) (domain.Exemption, error)
	// List returns one page of the exemptions, newest first. An unknown status, a negative
	// offset or a limit that is not 1..usecase.MaxExemptionList (0 is the default page) fails with
	// domain.ErrInvalidExemption. total is every exemption matching the filters, not the page size.
	List(ctx context.Context, q ExemptionQuery) (page []domain.Exemption, total int, err error)
	// Now is the clock the statuses are read against.
	Now() time.Time
}

// ExemptionQuery selects one page of exemptions, newest first (then by id, so the paging is stable).
type ExemptionQuery struct {
	// CustomerID limits the page to one customer when not blank.
	CustomerID string
	// Status limits it to the exemptions in that status at Now when not blank (domain.Exemption.StatusAt).
	Status domain.ExemptionStatus
	// Now is the instant Status is read at; the use case sets it from its clock.
	Now time.Time
	// Limit is the page size, Offset the number of exemptions skipped.
	Limit, Offset int
}

// ExemptionGrant is the request to exempt a customer.
type ExemptionGrant struct {
	CustomerID string
	// Currency is an ISO 4217 code; blank or "ALL" is every currency.
	Currency   string
	Reason     string
	ValidFrom  time.Time
	ValidUntil *time.Time
}

// ErasureStore erases the data of a customer who was deleted (docs/architecture/PERSONAL_DATA.md 4).
type ErasureStore interface {
	// EraseCustomer is the whole erase in one transaction (4.3): the credit exemptions are
	// deleted; the credit history is deleted unless there are open arrears or a recent default, in
	// which case the row is kept, restricted (4.6 and 4.7); the audit rows are redacted and the
	// customer is written to the tombstone ledger. It is idempotent: a second call changes nothing
	// (a kept row keeps its original request time) and reports the same.
	EraseCustomer(ctx context.Context, customerID string) (domain.ErasureResult, error)
}

// ErasureUseCase is what the evt.customer.deleted consumer needs.
type ErasureUseCase interface {
	// EraseCustomer erases the customer and confirms it (evt.privacy.customer.erased).
	EraseCustomer(ctx context.Context, customerID string) error
}

// RetentionStore removes the credit-history rows kept after an erasure once nothing justifies them.
type RetentionStore interface {
	// PurgeRestricted deletes the restricted rows whose arrears are settled and that have no recent
	// default, and those erased more than retentionMonths months ago, and redacts their audit rows.
	// It returns the number of rows deleted.
	PurgeRestricted(ctx context.Context, retentionMonths int) (int64, error)
}
