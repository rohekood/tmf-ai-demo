// Package ports declares what the use cases need from the outside: the repository and the payment
// gateway.
package ports

import (
	"context"
	"errors"
	"time"

	"tmf/services/account-payment/internal/core/domain"
)

// ErrNoTransaction is returned by Repository.SaveOutboxEvent outside WithPaymentLock.
var ErrNoTransaction = errors.New("ports: outbox event saved outside WithPaymentLock: no transaction in context")

// Repository is the secondary port: the stored billing accounts and payments.
type Repository interface {
	// CreateAccount stores the account, or returns domain.ErrAccountExists when its customer
	// already has one (the customer id is unique), or domain.ErrCustomerErased when the customer
	// was erased (the ledger is read under the customer's erase lock, so a create racing an erase
	// either commits first, and the erase anonymises it, or sees the ledger and stores nothing).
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
	// CustomerErased reports whether the customer is in the tombstone ledger (PERSONAL_DATA.md 4.5):
	// an event or a request that would store data of an erased customer writes nothing.
	CustomerErased(ctx context.Context, customerID string) (bool, error)
	// SavePayment stores the payment unless the account already has one for the same
	// idempotency key. It returns the stored payment (the argument when created, else the earlier
	// one) and whether this call created it, so two concurrent captures with one key store one
	// payment.
	SavePayment(ctx context.Context, p domain.Payment) (stored domain.Payment, created bool, err error)
	// WithPaymentLock runs fn while holding a lock on (accountID, key) that is shared by every
	// replica using the database: a concurrent call with the same pair waits until fn returns
	// (or its ctx ends, which returns the context error) and then runs fn itself. The lock is
	// released when fn returns or the process or its database connection dies, so a crashed
	// holder never blocks the key. An error of fn is returned unchanged. A call made inside
	// another call's fn joins its transaction: it takes its lock on it (released with the outer
	// call, not when its own fn returns) and holds no second connection.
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
	// PaymentMethodOnFile returns the provider token of the method the account was last paid
	// with: the payment method of its most recent payment the gateway captured (done, voided or
	// refunded: a declined one proved nothing), or domain.ErrNotFound when it has none. A token is
	// only ever the one the customer gave at checkout; nothing here invents one.
	PaymentMethodOnFile(ctx context.Context, accountID string) (string, error)
	// ListPaymentsByKey returns the payments of every account with the idempotency key (the saga
	// id, for a saga's payment), oldest first.
	ListPaymentsByKey(ctx context.Context, key string) ([]domain.Payment, error)
	// VoidPayment moves the payment from done to voided and reports whether it did; a payment
	// that is not done (declined, already voided) or unknown is false, not an error. It is one
	// conditional UPDATE, so two concurrent voids change it once.
	VoidPayment(ctx context.Context, id string, now time.Time) (bool, error)
	// RefundPayment moves the payment from done to refunded, storing the gateway's reference of
	// the refund, and reports whether it did; a payment that is not done (declined, voided,
	// already refunded) or unknown is false, not an error. It is one conditional UPDATE, so two
	// concurrent refunds change it once.
	RefundPayment(ctx context.Context, id, refundReference string, now time.Time) (bool, error)
	// RecordVoid remembers that the key was voided, whether or not a payment existed, so a capture
	// for it that arrives later is refused (IsVoided). Recording a key again is not an error.
	RecordVoid(ctx context.Context, key, reason string, now time.Time) error
	// IsVoided reports whether the key was recorded by RecordVoid.
	IsVoided(ctx context.Context, key string) (bool, error)
	// HasPaymentMethod reports whether one of the account's payments that the gateway did not decline
	// was made with the payment method token: the proof that the method is on the customer's own
	// account, which a consent requires.
	HasPaymentMethod(ctx context.Context, accountID, paymentMethodRef string) (bool, error)
	// SaveConsent stores the consent unless the account already has an active one for the same
	// method, text version and order (a repeat of the same agreement): it returns the stored consent
	// (the argument when created, else the earlier one) and whether this call created it. A standing
	// consent that keeps being withdrawn while it is read back is domain.ErrConsentChanged.
	SaveConsent(ctx context.Context, c domain.Consent) (stored domain.Consent, created bool, err error)
	// GetConsent returns the consent with the id, or domain.ErrNotFound.
	GetConsent(ctx context.Context, id string) (domain.Consent, error)
	// ListConsents returns consents newest first; a non-empty accountID keeps only that account's.
	ListConsents(ctx context.Context, accountID string, offset, limit int) ([]domain.Consent, error)
	// WithdrawConsent sets the withdrawal time of an active consent and reports whether it did; a
	// consent already withdrawn or unknown is false, not an error. It is one conditional UPDATE.
	WithdrawConsent(ctx context.Context, id string, now time.Time) (bool, error)
	// ConsentsFor returns every consent of the account for the payment method, withdrawn or not. Inside
	// WithPaymentLock it keeps the rows from changing until the lock ends (SELECT ... FOR SHARE), so a
	// withdrawal waits for a charge that read the consent, or the charge sees the withdrawal.
	ConsentsFor(ctx context.Context, accountID, paymentMethodRef string) ([]domain.Consent, error)
	// SaveOutboxEvent stores an event for the relay to publish (transactional outbox), on the
	// transaction of the surrounding WithPaymentLock: it commits or rolls back with the changes made
	// there, so a stored change and its announcement are never apart. Outside WithPaymentLock it
	// fails with ErrNoTransaction. The event is marshalled to JSON; the acting user and correlation
	// id of ctx are kept as headers, never a credential. Delivery is at least once.
	SaveOutboxEvent(ctx context.Context, routingKey string, event any) error
}

// Gateway is the secondary port to the payment gateway that captures the money, an external
// system: its provider contract is docs/interfaces/external/payment-gateway.md and every adapter
// must pass ports/gatewaycontract. The only implementation is the in-process mock
// (adapter/gateway), for test and staging; GATEWAY_PROVIDER chooses it (cmd/server/gateway.go).
type Gateway interface {
	// Capture asks the gateway to capture the amount. A refusal is a result (Approved false),
	// not an error; an error means the gateway could not be asked or did not answer, and nothing
	// was captured. The gateway must honour the idempotency key: req.AccountID with
	// req.IdempotencyKey identify the capture, so asking again with them (after the payment row
	// was lost to a failed commit) returns the first answer and captures nothing more; an
	// implementation over a real provider passes that pair as the provider's idempotency key.
	Capture(ctx context.Context, req domain.CaptureRequest) (domain.GatewayResult, error)
	// Void gives back the money of an approved capture, named by the gateway's reference of it.
	// It must be idempotent: voiding a reference twice is not an error and gives back once. An
	// error means the gateway did not answer, and the capture may still stand.
	Void(ctx context.Context, reference string) error
	// Refund gives money of a settled capture back to the customer. The gateway must honour the
	// refund's own idempotency key (req.AccountID with req.IdempotencyKey): asking again returns
	// the first answer and refunds nothing more, the same key with another request is an error
	// wrapping domain.ErrKeyReused. The refunds of one capture must not sum to more than it took:
	// beyond that the gateway answers a refusal (Refunded false with a reason), which is a result,
	// not an error, like a declined capture. An error means the gateway did not answer and the
	// refund may or may not have happened; asking again with the same key is safe.
	Refund(ctx context.Context, req domain.RefundRequest) (domain.RefundResult, error)
}

// CustomerEraser is the port of evt.customer.deleted (PERSONAL_DATA.md 4): one local transaction
// that anonymises the customer's billing account and payments, redacts the audit copies, scrubs the
// outbox rows that name the customer, writes the tombstone and queues the confirmation. It is
// idempotent: a second call changes nothing and still queues a confirmation.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}

// RetentionResult is what one run of the retention job deleted.
type RetentionResult struct {
	Payments int64
	Accounts int64
}

// RetentionStore is the store of the retention job (PERSONAL_DATA.md 4.7): it deletes the
// anonymised payments and billing accounts whose legal period has passed.
type RetentionStore interface {
	// PurgeErased deletes the payments of anonymised accounts whose financial year of issue ended
	// at least retentionMonths ago, then the anonymised accounts that have no payment left and were
	// created at least retentionMonths ago. Accounts and payments of customers that exist are never touched.
	PurgeErased(ctx context.Context, retentionMonths int) (RetentionResult, error)
}

// UseCase is the primary port.
type UseCase interface {
	// CreateAccount creates the billing account of a customer, or domain.ErrAccountExists, or
	// domain.ErrCustomerErased.
	CreateAccount(ctx context.Context, customerID, name, description string) (domain.Account, error)
	// EnsureAccount makes sure the customer has a billing account, for the customer-created event:
	// it creates the account (named after customerName, which may be empty) and reports true, or
	// reports false when the customer already has one (a redelivery, or the account a POST created
	// first), or when the customer was erased (nothing is stored, PERSONAL_DATA.md 4.5). Concurrent
	// calls, and a concurrent POST, create one account. A blank or over-long customer id is
	// domain.ErrInvalid.
	EnsureAccount(ctx context.Context, customerID, customerName string) (created bool, err error)
	// SyncCustomer follows a customer change (evt.customer.updated, evt.customer.stateChange): it
	// renames the customer's account to "Billing account of <customerName>" when the account's name
	// is derived (a name a client chose with POST is kept) and the customer has a name, and sets
	// the account state from customerStatus (Active, Suspended, Closed: domain.AccountStateFor)
	// when it is not empty. changed reports whether anything was written. A customer without an
	// account is not an error (nothing to follow), and neither is an erased customer (nothing is
	// written, PERSONAL_DATA.md 4.5); an unknown status or a blank or over-long customer id is
	// domain.ErrInvalid and nothing is written. Idempotent.
	SyncCustomer(ctx context.Context, customerID, customerName, customerStatus string) (changed bool, err error)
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
	// AuthorizeSagaPayment answers the checkout saga's cmd.payment.transaction.authorize: it
	// captures the amount against the billing account of the customer with the saga id as the
	// idempotency key, so a redelivered command returns the first answer and captures nothing more.
	// A refusal is a result (Authorized false with a decline reason), not an error: no billing
	// account, an account that is not active, a gateway decline, an invalid amount, a saga that
	// was already voided. A free cart (amount zero) is authorised without a capture. An error
	// means the answer could not be produced (storage, gateway down) and the command is retried;
	// a blank or malformed saga id is domain.ErrInvalid.
	AuthorizeSagaPayment(ctx context.Context, p domain.SagaPayment) (domain.SagaPaymentResult, error)
	// VoidSagaPayment answers cmd.payment.void: it undoes the captured payment of the saga and
	// returns the result for evt.payment.voided (domain.VoidResultVoided, VoidResultAlreadyVoided,
	// VoidResultNotAuthorized). Idempotent. It also remembers the saga as voided, so an
	// authorisation that is processed afterwards is declined (domain.DeclineSagaVoided) and no
	// money stays captured for a saga that gave up. A blank or malformed saga id is
	// domain.ErrInvalid.
	VoidSagaPayment(ctx context.Context, sagaID, reason string) (string, error)
	// CancelSagaPayment is the payment side of a cancelled product order (evt.order.management.
	// cancelled; sagaId is the idempotency key of the order's capture). Under the saga's lock: a
	// done payment is refunded in full through the gateway (a cancel is whole-order), a payment
	// already refunded is domain.CancelAlreadyRefunded (a redelivery), one already voided by the
	// saga's compensation is domain.VoidResultAlreadyVoided (nothing is refunded twice), and when
	// nothing was captured (no payment yet, a declined one, a free cart) the saga is remembered as
	// voided so a capture that arrives later is declined, domain.VoidResultNotAuthorized.
	// Idempotent. A gateway that does not answer, or answers after the call's deadline, is an
	// error and the event is retried; a definite refusal is domain.ErrRefundDeclined; a blank or
	// malformed saga id is domain.ErrInvalid.
	CancelSagaPayment(ctx context.Context, sagaID, reason string) (domain.CancelPaymentResult, error)
	// RefundBillPayment is the operator's refund of a payment that names a customer bill: the whole
	// payment is given back through the gateway under the payment's lock (the key of its capture),
	// idempotently: a payment already refunded is domain.BillAlreadyRefunded, answered again with the
	// stored refund (and announced again). An unknown or
	// malformed id is domain.ErrNotFound, a payment that names no bill domain.ErrNotBillPayment
	// (checkout payments are given back by the order's cancel), one declined or voided
	// domain.ErrNotRefundable, a definite gateway refusal domain.ErrRefundDeclined; a gateway that
	// does not answer is an error and nothing is stored. The refund and its evt.payment.refunded are
	// stored in one transaction (the outbox), so an answer without an error means the notice will be
	// delivered even if the broker is down now. The acting operator is carried by the context (the
	// audit trigger records it).
	RefundBillPayment(ctx context.Context, paymentID string) (domain.BillRefundResult, error)
	// CollectBill charges an issued bill to the customer's billing account with the payment method
	// on file (off session), once per bill: the idempotency key is derived from the bill id
	// (domain.BillKeyFor), so a repeat, a retry after a crash in the middle of the charge and a
	// second replica all get the first answer and the gateway is asked once. The payment names the
	// bill (Billing and Invoicing allocates it). A decline is a result (the stored payment, status
	// declined), not an error. A customer without an account is domain.ErrUnknownAccount, an
	// inactive or closed account domain.ErrAccountNotActive, an account with no method on file
	// domain.ErrNoPaymentMethod, the same bill with another amount or currency domain.ErrKeyReused,
	// an invalid request domain.ErrInvalid, a gateway that does not answer an error (nothing is
	// stored; ask again). A repeat of an earlier collection answers replayed true, also after the
	// account became inactive (it is the stored result, not a new charge).
	//
	// A bill is charged only under a customer's consent to recurring charges with that method, given
	// at least ConsentClockSkew before req.BillIssuedAt and not withdrawn (domain.ConsentFor): otherwise nothing is
	// charged and the error is domain.ErrNoConsent, ErrConsentWithdrawn or ErrConsentAfterBill.
	CollectBill(ctx context.Context, req domain.CollectRequest) (p domain.Payment, replayed bool, err error)
	// RecordConsent stores the customer's agreement to recurring charges (the time is the server's
	// clock). A repeat of an agreement that still stands answers the stored consent (created false).
	// A customer without an account is domain.ErrUnknownAccount, an invalid request domain.ErrInvalid.
	RecordConsent(ctx context.Context, req domain.ConsentRequest) (c domain.Consent, created bool, err error)
	// WithdrawConsent withdraws a consent; withdrawing one already withdrawn answers it again
	// (changed false). An unknown id is domain.ErrNotFound.
	WithdrawConsent(ctx context.Context, id string) (c domain.Consent, changed bool, err error)
	// GetConsent returns the consent with the id, or domain.ErrNotFound.
	GetConsent(ctx context.Context, id string) (domain.Consent, error)
	// ListConsents returns the consents, newest first; a non-empty customerID keeps only that
	// customer's (none when the customer has no account).
	ListConsents(ctx context.Context, customerID string, offset, limit int) ([]domain.Consent, error)
}
