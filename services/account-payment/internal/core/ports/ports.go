// Package ports declares what the use cases need from the outside: the repository and the payment
// gateway.
package ports

import (
	"context"
	"time"

	"tmf/services/account-payment/internal/core/domain"
)

// Repository is the secondary port: the stored billing accounts and payments.
type Repository interface {
	// CreateAccount stores the account, or returns domain.ErrAccountExists when its customer
	// already has one (the customer id is unique).
	CreateAccount(ctx context.Context, a domain.Account) error
	// GetAccount returns the account with the id, or domain.ErrNotFound.
	GetAccount(ctx context.Context, id string) (domain.Account, error)
	// ListAccounts returns accounts newest first; a non-empty customerID keeps only that
	// customer's.
	ListAccounts(ctx context.Context, customerID string, offset, limit int) ([]domain.Account, error)
	// RenameDerivedAccount renames the customer's account to name when the account's name is
	// still derived (never chosen by a client) and differs from name; it reports whether it
	// changed a row. No account, a chosen name or the same name is false, not an error.
	RenameDerivedAccount(ctx context.Context, customerID, name string, now time.Time) (bool, error)
	// SetAccountState sets the state of the customer's account and reports whether it changed a
	// row; no account, or one already in that state, is false, not an error.
	SetAccountState(ctx context.Context, customerID, state string, now time.Time) (bool, error)
	// SavePayment stores the payment unless the account already has one for the same
	// idempotency key. It returns the stored payment (the argument when created, else the earlier
	// one) and whether this call created it, so two concurrent captures with one key store one
	// payment.
	SavePayment(ctx context.Context, p domain.Payment) (stored domain.Payment, created bool, err error)
	// WithPaymentLock runs fn while holding a lock on (accountID, key) that is shared by every
	// replica using the database: a concurrent call with the same pair waits until fn returns
	// (or its ctx ends, which returns the context error) and then runs fn itself. The lock is
	// released when fn returns or the process or its database connection dies, so a crashed
	// holder never blocks the key. An error of fn is returned unchanged.
	WithPaymentLock(ctx context.Context, accountID, key string, fn func(ctx context.Context) error) error
	// LockAccount returns the account with the id, or domain.ErrNotFound, and keeps its row
	// from changing until the surrounding WithPaymentLock ends (SELECT ... FOR SHARE in the
	// lock's transaction): a state change waits for the capture, or the capture sees it. Call it
	// only inside WithPaymentLock's fn. Lock order: the payment lock first, then the account row;
	// state changes take only the row, so the two cannot deadlock.
	LockAccount(ctx context.Context, id string) (domain.Account, error)
	// GetPayment returns the payment with the id, or domain.ErrNotFound.
	GetPayment(ctx context.Context, id string) (domain.Payment, error)
	// GetPaymentByKey returns the account's payment for the idempotency key, or
	// domain.ErrNotFound.
	GetPaymentByKey(ctx context.Context, accountID, key string) (domain.Payment, error)
	// ListPayments returns payments newest first; a non-empty accountID keeps only that account's.
	ListPayments(ctx context.Context, accountID string, offset, limit int) ([]domain.Payment, error)
}

// Gateway is the secondary port to the payment gateway that captures the money. The only
// implementation is the in-process mock (adapter/gateway).
type Gateway interface {
	// Capture asks the gateway to capture the amount. A refusal is a result (Approved false),
	// not an error; an error means the gateway could not be asked or did not answer, and nothing
	// was captured. The gateway must honour the idempotency key: req.AccountID with
	// req.IdempotencyKey identify the capture, so asking again with them (after the payment row
	// was lost to a failed commit) returns the first answer and captures nothing more; an
	// implementation over a real provider passes that pair as the provider's idempotency key.
	Capture(ctx context.Context, req domain.CaptureRequest) (domain.GatewayResult, error)
}

// UseCase is the primary port.
type UseCase interface {
	// CreateAccount creates the billing account of a customer, or domain.ErrAccountExists.
	CreateAccount(ctx context.Context, customerID, name, description string) (domain.Account, error)
	// EnsureAccount makes sure the customer has a billing account, for the customer-created event:
	// it creates the account (named after customerName, which may be empty) and reports true, or
	// reports false when the customer already has one (a redelivery, or the account a POST created
	// first). Concurrent calls, and a concurrent POST, create one account. A blank or over-long
	// customer id is domain.ErrInvalid.
	EnsureAccount(ctx context.Context, customerID, customerName string) (created bool, err error)
	// SyncCustomer follows a customer change (evt.customer.updated, evt.customer.stateChange): it
	// renames the customer's account to "Billing account of <customerName>" when the account's name
	// is derived (a name a client chose with POST is kept) and the customer has a name, and sets
	// the account state from customerStatus (Active, Suspended, Closed: domain.AccountStateFor)
	// when it is not empty. changed reports whether anything was written. A customer without an
	// account is not an error (nothing to follow), an unknown status or a blank or over-long
	// customer id is domain.ErrInvalid and nothing is written. Idempotent.
	SyncCustomer(ctx context.Context, customerID, customerName, customerStatus string) (changed bool, err error)
	// CloseCustomerAccount closes the account of a deleted customer (evt.customer.deleted) and
	// reports whether it did; the account and its payments are kept. A customer without an
	// account, or one already closed, is false, not an error. Idempotent.
	CloseCustomerAccount(ctx context.Context, customerID string) (closed bool, err error)
	GetAccount(ctx context.Context, id string) (domain.Account, error)
	ListAccounts(ctx context.Context, customerID string, offset, limit int) ([]domain.Account, error)
	// CapturePayment captures a payment against a billing account. It is idempotent on
	// (account, IdempotencyKey): the same key with the same request returns the stored payment
	// (replayed true) and asks the gateway nothing; the same key with a different request is
	// domain.ErrKeyReused. Concurrent calls with one pair are serialised, so the gateway is asked
	// once and the others wait, then replay the stored payment. An unknown account is domain.ErrUnknownAccount, an inactive or closed one domain.ErrAccountNotActive (a replay of an earlier capture still answers).
	CapturePayment(ctx context.Context, req domain.CaptureRequest) (p domain.Payment, replayed bool, err error)
	GetPayment(ctx context.Context, id string) (domain.Payment, error)
	ListPayments(ctx context.Context, accountID string, offset, limit int) ([]domain.Payment, error)
}
