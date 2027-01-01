// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

	"tmf/services/customer-engagement/internal/core/domain"
)

// Repository stores messages, accounts and accruals. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// CreateMessage inserts m unless its order (or, for a bill message, its bill) already has a
	// message of that type, and returns the stored message (the existing one when it was not
	// inserted) with whether it was inserted.
	CreateMessage(ctx context.Context, m domain.Message) (stored domain.Message, inserted bool, err error)
	// MarkMessageSent moves the message to completed at sentAt.
	MarkMessageSent(ctx context.Context, id string, sentAt time.Time) error
	// ClaimMessage moves the message to inProgress at at, in its own transaction before the channel
	// is called, so a crash after the send leaves a claim that nothing sends again (at most once).
	ClaimMessage(ctx context.Context, id string, at time.Time) error
	// RecordSendFailure counts one failed channel send of the claimed message, releases the claim
	// and moves the message to failed once the count reaches ceiling (else back to initial); it
	// returns the message's state afterwards.
	RecordSendFailure(ctx context.Context, id string, ceiling int) (state string, err error)
	// LockMessageForResend locks the message row until the transaction ends and returns it, so
	// one sender (a resend or the event consumer's delivery) at a time holds it. domain.ErrNotFound for an unknown id,
	// domain.ErrResendInProgress when another transaction holds the row.
	LockMessageForResend(ctx context.Context, id string) (domain.Message, error)
	// CompleteResend moves the message to completed at sentAt and resets its failed-send count.
	CompleteResend(ctx context.Context, id string, sentAt time.Time) error
	// FailResend leaves the message failed with the one failed send of the resend counted.
	FailResend(ctx context.Context, id string) error

	// SaveDeadLetter keeps the dead-lettered completed event under its order (one per order): a
	// first one is inserted open; one that dead-letters again refreshes the reason, detail and
	// time of an open one and leaves an accrued one as it is.
	SaveDeadLetter(ctx context.Context, d domain.DeadLetter) error
	// GetDeadLetter reads the order's dead letter without locking it (the replay looks the customer
	// up between this read and the lock). domain.ErrNotFound when the order has none.
	GetDeadLetter(ctx context.Context, orderID string) (domain.DeadLetter, error)
	// LockDeadLetter locks the order's dead letter until the transaction ends and returns it, so
	// one replay at a time holds it. domain.ErrNotFound when the order has none,
	// domain.ErrReplayInProgress when another transaction holds it.
	LockDeadLetter(ctx context.Context, orderID string) (domain.DeadLetter, error)
	// SettleDeadLetter records one replay of the locked dead letter at at: its state, and the
	// reason and detail that now apply.
	SettleDeadLetter(ctx context.Context, orderID, state, reason, detail string, at time.Time) error
	// ListDeadLetters returns a page of dead letters, newest first, and their total; state and
	// reason filter when not empty.
	ListDeadLetters(ctx context.Context, state, reason string, offset, limit int) ([]domain.DeadLetter, int64, error)
	// HasAccrual reports whether the order already accrued points.
	HasAccrual(ctx context.Context, orderID string) (bool, error)
	// OrderCustomer returns the customer of the order from any message already stored for it, or
	// "" when the service has none (an event without a customerId, e.g. from an older Order Management, leaves the lookup to this).
	OrderCustomer(ctx context.Context, orderID string) (string, error)
	// AppointmentCustomer returns the customer of the appointment from a message already stored for
	// it (its booking notification), or "" when the service has none.
	AppointmentCustomer(ctx context.Context, appointmentID string) (string, error)
	GetMessage(ctx context.Context, id string) (domain.Message, error)
	// ListMessages returns the customer's messages, newest first, and their total.
	ListMessages(ctx context.Context, customerID string, offset, limit int) ([]domain.Message, int64, error)

	// Accrue records a and adds its points to the customer's account, in one step, unless the
	// order already accrued: it reports whether it did (false for a duplicate, nothing changed).
	Accrue(ctx context.Context, a domain.Accrual, accountID string) (accrued bool, err error)
	GetAccount(ctx context.Context, id string) (domain.LoyaltyAccount, error)
	// ListAccounts returns the customer's account (none before the first completed order).
	ListAccounts(ctx context.Context, customerID string) ([]domain.LoyaltyAccount, error)

	// Reverse takes back what of the order's accrued points is still unspent, recording the
	// reversal under id once per order (a repeat changes nothing). A zero Reversal means the
	// order never accrued.
	Reverse(ctx context.Context, orderID, id string, at time.Time) (domain.Reversal, error)
	// Redeem spends points of the customer (soonest-expiring first, expired lots skipped) under
	// the caller's reference, once per (customer, reference): it reports false for a repeat.
	// domain.ErrInsufficientPoints when the unexpired points do not cover it; then nothing changes.
	Redeem(ctx context.Context, id, customerID string, points int64, reference string, at time.Time) (applied bool, err error)
	// DueLots returns up to limit accruals with unspent points that expired by at, leaving out the
	// lots whose ids are in skip (the ones a sweep already failed on).
	DueLots(ctx context.Context, at time.Time, limit int, skip []string) ([]domain.Transaction, error)
	// Expire forfeits the unspent points of the accrual lotID when they expired by at, recording
	// the expiry under id; it returns the points taken (0: nothing was due).
	Expire(ctx context.Context, lotID, id string, at time.Time) (int64, error)
	// ListTransactions returns a page of the customer's ledger, newest first, and its total.
	ListTransactions(ctx context.Context, customerID string, offset, limit int) ([]domain.Transaction, int64, error)
	GetTransaction(ctx context.Context, id string) (domain.Transaction, error)
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// Customers tells what kind of customer an id is (Customer Management owns that).
type Customers interface {
	// PartyType returns the party type recorded on the customer (Individual, Organization, or ""
	// when none was recorded). domain.ErrNotFound for an unknown customer; any other error is a
	// failure of the lookup itself (retryable).
	PartyType(ctx context.Context, customerID string) (string, error)
}

// Contacts resolves where to reach a customer (Customer Management owns that). The address is
// returned to the channel for one send and is never stored or logged by this service.
type Contacts interface {
	// Email returns the customer's e-mail address. domain.ErrNoContact when the customer has none
	// (or is unknown), any other error is a failure of the lookup itself (retryable).
	Email(ctx context.Context, customerID string) (string, error)
}

// Channel delivers a message to its receiver. Implementations: the mock channel that writes a
// redacted line to the log, and the e-mail channel (SMTP) that resolves the address through
// Contacts at send time. An error must not carry the contact: the use case does not log it.
type Channel interface {
	Send(ctx context.Context, m domain.Message) error
}

// Engagement is what the event handlers and the REST handlers call.
type Engagement interface {
	// OrderCreated sends the order-created notification, once per order.
	OrderCreated(ctx context.Context, e domain.OrderEvent) error
	// OrderCompleted sends the order-completed notification and accrues the order's points, each
	// once per order.
	OrderCompleted(ctx context.Context, e domain.OrderEvent) error
	// OrderHeld sends the order-on-hold notification (evt.order.management.held), once per order.
	OrderHeld(ctx context.Context, e domain.OrderEvent) error
	// OrderCancelled sends the order-cancelled notification when the cancel command really
	// cancelled the order (evt.order.management.cancelled, result cancelled), once per order.
	OrderCancelled(ctx context.Context, e domain.OrderEvent) error
	// OrderReviewed sends the order-not-approved notification for a rejected review
	// (evt.order.management.reviewed), once per order; an approval sends nothing.
	OrderReviewed(ctx context.Context, e domain.OrderEvent) error

	// BillIssued sends the new-bill notification (evt.bill.issued): one record per bill, a redelivery
	// sends nothing more, a crash after the send may repeat it (the provider dedups by Message.ID).
	BillIssued(ctx context.Context, e domain.BillEvent) error

	// AppointmentBooked sends the appointment-booked notification (evt.appointment.booked): one
	// record per appointment, a redelivery sends nothing more. An event with no customer the service can
	// find is logged and dropped.
	AppointmentBooked(ctx context.Context, e domain.AppointmentEvent) error
	// AppointmentCompleted sends the visit-completed notification (evt.workorder.completed): one
	// record per appointment. The event carries no customer, so it is that of the appointment's booking
	// notification, else that of the order's messages.
	AppointmentCompleted(ctx context.Context, e domain.AppointmentEvent) error

	GetMessage(ctx context.Context, id string) (domain.Message, error)
	ListMessages(ctx context.Context, customerID string, offset, limit int) ([]domain.Message, int64, error)
	// Resend is the operator's re-send of a message left initial or failed: it resets the
	// message's attempts and sends it once through the channel, under one row lock, so
	// concurrent resends send once. A completed message is returned as it is, sent again by
	// no one. domain.ErrNotFound for an unknown id (an erased customer's messages are deleted, so
	// they are unknown too), domain.ErrResendInProgress when another resend holds the message,
	// domain.ErrSendFailed when the channel refused it (the message is failed again).
	Resend(ctx context.Context, id string) (domain.Message, error)
	// RecordDeadLetter keeps a completed event the consumer gave up on (cause is its last error)
	// so an operator can list it with its reason and replay it. An event that cannot be replayed
	// by order id (no valid orderId or customerId) is refused with domain.ErrInvalidEvent.
	RecordDeadLetter(ctx context.Context, e domain.OrderEvent, cause error) error
	// ListDeadLetters is the operator's view of the dead-lettered completed events, newest first;
	// state (domain.DeadLetterOpen, DeadLetterAccrued) and reason filter when not empty, an
	// unknown one is domain.ErrInvalidRequest.
	ListDeadLetters(ctx context.Context, state, reason string, offset, limit int) ([]domain.DeadLetter, int64, error)
	// ReplayCompleted is the operator's replay of a dead-lettered completed event by order id:
	// it reads the customer's type now and accrues the order's points on that basis, under one row
	// lock so concurrent replays credit once (the loser is domain.ErrReplayInProgress). An order
	// that accrued already is a no-op (Credited false). A cause that still stands is a
	// *domain.ReplayRefused carrying the reason; the dead letter stays open. domain.ErrNotFound
	// for an order with no dead letter.
	ReplayCompleted(ctx context.Context, orderID string) (domain.Replay, error)
	GetAccount(ctx context.Context, id string) (domain.LoyaltyAccount, error)
	ListAccounts(ctx context.Context, customerID string) ([]domain.LoyaltyAccount, error)
	// ListTransactions is the customer's points ledger (TMF658 loyaltyTransaction), newest first.
	ListTransactions(ctx context.Context, customerID string, offset, limit int) ([]domain.Transaction, int64, error)
	GetTransaction(ctx context.Context, id string) (domain.Transaction, error)

	// Redeem spends points of the customer as a discount on an order of orderAmount (a decimal
	// string), under the caller's reference, once per reference. It refuses more points than
	// the configured maximum share of the order (domain.ErrRedemptionTooLarge) and more than the
	// customer has unexpired (domain.ErrInsufficientPoints); then nothing changes. The result is
	// the discount the points are worth in currency (ISO 4217), rounded down to its minor unit. It is not on the REST API: the checkout flow that calls
	// it is real-loyalty-checkout-redemption.
	Redeem(ctx context.Context, customerID string, points int64, reference, orderAmount, currency string) (discount string, err error)
	// RedemptionLimit is the most points an order of orderAmount (in currency, ISO 4217) may be
	// paid with, and what they are worth (the configured point value and maximum share, rounded
	// down to the currency's minor unit).
	RedemptionLimit(orderAmount, currency string) (domain.RedemptionLimit, error)
	// ExpirePoints forfeits the unspent points of every accrual that expired, and returns how
	// many points it took.
	ExpirePoints(ctx context.Context) (int64, error)
}
