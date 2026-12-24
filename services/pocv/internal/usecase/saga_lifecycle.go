package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"

	"github.com/google/uuid"
)

type sagaUseCase struct {
	repo          ports.SagaRepository
	tm            ports.TransactionManager
	cartClient    ports.CartClient
	credit        ports.CreditClient
	creditTimeout time.Duration
}

// DefaultCreditTimeout bounds the wait for Credit Check, as the BFF's checkout pre-check does.
const DefaultCreditTimeout = 10 * time.Second

// SagaOption configures NewSagaUseCase.
type SagaOption func(*sagaUseCase)

// WithCreditClient gates the quote handover on Credit Check. Without it StartSagaFromQuote fails
// closed: it returns an error and starts nothing.
func WithCreditClient(c ports.CreditClient) SagaOption {
	return func(u *sagaUseCase) { u.credit = c }
}

// WithCreditTimeout overrides DefaultCreditTimeout.
func WithCreditTimeout(d time.Duration) SagaOption {
	return func(u *sagaUseCase) { u.creditTimeout = d }
}

func NewSagaUseCase(repo ports.SagaRepository, tm ports.TransactionManager, cartClient ports.CartClient, opts ...SagaOption) ports.SagaUseCase {
	u := &sagaUseCase{
		repo:          repo,
		tm:            tm,
		cartClient:    cartClient,
		creditTimeout: DefaultCreditTimeout,
	}
	for _, o := range opts {
		o(u)
	}
	return u
}

func (u *sagaUseCase) StartSaga(ctx context.Context, cartID, sagaID string) error {
	return u.start(ctx, cartID, sagaID, func(ctx context.Context) (map[string]any, error) {
		cart, err := u.cartClient.GetCart(ctx, cartID)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch cart: %w", err)
		}
		return cart, nil
	})
}

// StartSagaFromQuote starts the checkout saga for an accepted quote: the same saga as a cart
// checkout (inventory, payment, order creation), working from the quote's snapshot instead of the
// live cart, so the customer pays what was quoted. The quote id is the saga id, which makes the
// handover idempotent (evt.quote.accepted is at-least-once): a redelivery finds the saga by id,
// whatever state it is in.
//
// The handover never starts an order the customer could not get from the cart:
//   - a cart with a running saga: the quote id becomes an alias of it only if that saga is for the
//     same cart version and totals as the quote; any other saga is a conflict (see rejectQuote);
//   - a cart that was already checked out (a COMPLETED saga) is refused, not ordered twice;
//   - Credit Check must approve the customer for the quoted gross, as for a cart checkout. No
//     answer (timeout, broker down, error) is an error that is returned, so the event is
//     redelivered and nothing is started: it fails closed. A declined or referred customer ends
//     the handover in a FAILED saga with the reason.
//
// A refusal is recorded as a saga with id = quote id, status FAILED, step INIT and the reason in
// its history, plus an evt.order.saga.status.changed event, so it is visible (query.pocv.saga.get)
// and a redelivery is a no-op. No inventory is reserved and no payment is made.
func (u *sagaUseCase) StartSagaFromQuote(ctx context.Context, q domain.AcceptedQuote) (domain.QuoteHandover, error) {
	if dup, err := u.GetSaga(ctx, q.QuoteID); err != nil || dup != nil {
		if err != nil {
			return domain.QuoteHandover{}, err
		}
		return domain.QuoteHandover{Outcome: domain.QuoteHandoverDuplicate}, nil
	}
	active, err := u.repo.GetActiveByCartID(ctx, q.CartID)
	if err != nil {
		return domain.QuoteHandover{}, err
	}
	if active != nil {
		return u.foldQuoteIntoActive(ctx, q, active)
	}
	done, err := u.repo.GetCompletedByCartID(ctx, q.CartID)
	if err != nil {
		return domain.QuoteHandover{}, err
	}
	if done != nil {
		return u.rejectQuote(ctx, q, domain.QuoteRejectedCartAlreadyOrdered, map[string]any{"completedSagaId": done.ID})
	}
	if reason, detail, err := u.creditGate(ctx, q); err != nil || reason != "" {
		if err != nil {
			return domain.QuoteHandover{}, err
		}
		return u.rejectQuote(ctx, q, reason, detail)
	}

	saga, events := u.newSaga(ctx, q.CartID, q.QuoteID, q.CartSnapshot())
	if err := u.createSaga(ctx, saga, events); err != nil {
		if errors.Is(err, domain.ErrActiveSagaExists) {
			if active, lookupErr := u.repo.GetActiveByCartID(ctx, q.CartID); lookupErr == nil && active != nil {
				return u.foldQuoteIntoActive(ctx, q, active)
			}
		}
		return domain.QuoteHandover{}, err
	}
	return domain.QuoteHandover{Outcome: domain.QuoteHandoverStarted}, nil
}

// foldQuoteIntoActive records the quote as an alias of the cart's running saga when that saga is
// the quote's order; otherwise the quote is rejected.
func (u *sagaUseCase) foldQuoteIntoActive(ctx context.Context, q domain.AcceptedQuote, active *domain.SagaInstance) (domain.QuoteHandover, error) {
	if !sagaMatchesQuote(active, q) {
		return u.rejectQuote(ctx, q, domain.QuoteRejectedCartMismatch, map[string]any{"activeSagaId": active.ID})
	}
	if err := u.aliasToExisting(ctx, active, q.QuoteID); err != nil {
		return domain.QuoteHandover{}, err
	}
	return domain.QuoteHandover{Outcome: domain.QuoteHandoverFolded}, nil
}

// sagaMatchesQuote reports whether the saga's cart snapshot is the quote's: same cart version,
// gross total and currency. A saga whose payload lacks any of them does not match.
func sagaMatchesQuote(saga *domain.SagaInstance, q domain.AcceptedQuote) bool {
	var cart struct {
		Version  *int     `json:"version"`
		Amount   *float64 `json:"totalPriceAmount"`
		Currency string   `json:"totalPriceCurrency"`
	}
	if err := json.Unmarshal(saga.Payload, &cart); err != nil || cart.Version == nil || cart.Amount == nil {
		return false
	}
	return *cart.Version == q.CartVersion &&
		math.Abs(*cart.Amount-q.Totals.Gross) < 0.005 &&
		currencyOrDefault(cart.Currency) == currencyOrDefault(q.Totals.Currency)
}

func currencyOrDefault(c string) string {
	if c = strings.TrimSpace(c); c != "" {
		return c
	}
	return domain.CreditCurrency
}

// creditGate asks Credit Check whether the quote's customer may be ordered for. It returns a
// rejection reason (with detail) for a decision that is not an approval, and an error when there
// is no decision. The quote's currency is sent as is (an unset one counts as EUR); a currency
// Credit Check has no thresholds for is a permanent refusal (CREDIT_CURRENCY_UNSUPPORTED), not a
// retry, as for the BFF.
func (u *sagaUseCase) creditGate(ctx context.Context, q domain.AcceptedQuote) (string, map[string]any, error) {
	currency := currencyOrDefault(q.Totals.Currency)
	if u.credit == nil {
		return "", nil, errors.New("credit check is not configured; refusing to start an order unscored")
	}
	callCtx, cancel := context.WithTimeout(ctx, u.creditTimeout)
	defer cancel()
	res, err := u.credit.Assess(callCtx, domain.CreditRequest{
		CustomerID: q.CustomerID, MonthlyAmount: q.Totals.Gross, Currency: currency, CartID: q.CartID, OrderID: q.QuoteID,
	})
	if errors.Is(err, domain.ErrCreditCurrencyUnsupported) {
		return domain.QuoteRejectedCreditCurrency, map[string]any{"currency": currency}, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("credit check: %w", err)
	}
	detail := map[string]any{"decision": res.Decision, "reasons": res.Reasons}
	switch res.Decision {
	case domain.CreditApproved:
		return "", nil, nil
	case domain.CreditDeclined:
		return domain.QuoteRejectedCreditDeclined, detail, nil
	case domain.CreditReferred:
		return domain.QuoteRejectedCreditReferred, detail, nil
	}
	return "", nil, fmt.Errorf("credit check: unknown decision %q", res.Decision)
}

// rejectQuote ends the handover of q without an order: a FAILED saga under the quote id whose
// history records why, and a status event carrying the reason. Nothing is reserved or charged.
func (u *sagaUseCase) rejectQuote(ctx context.Context, q domain.AcceptedQuote, reason string, detail map[string]any) (domain.QuoteHandover, error) {
	slog.WarnContext(ctx, "Quote handover rejected; no order started", "quoteId", q.QuoteID, "cartId", q.CartID, "reason", reason, "detail", detail)
	now := time.Now().UTC()
	history, _ := json.Marshal([]map[string]any{{"at": now, "event": "quote-handover-rejected", "reason": reason, "detail": detail}})
	payload, _ := json.Marshal(q.CartSnapshot())
	userID, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
	saga := &domain.SagaInstance{
		ID: q.QuoteID, CartID: q.CartID, UserID: userID, Status: domain.SagaStatusFailed, CurrentStep: domain.StepInit,
		Payload: payload, History: history, CreatedAt: now, UpdatedAt: now,
	}
	evt := statusEvent(ctx, saga, withReason(reason, detail))
	if err := u.createSaga(ctx, saga, []domain.OutboxEvent{evt}); err != nil {
		return domain.QuoteHandover{}, err
	}
	return domain.QuoteHandover{Outcome: domain.QuoteHandoverRejected, Reason: reason}, nil
}

func (u *sagaUseCase) createSaga(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	return u.tm.Run(ctx, func(ctx context.Context) error { return u.repo.Create(ctx, saga, events) })
}

// newSaga builds the IN_PROGRESS saga of cart under sagaID and the events that start it: the
// inventory reservation command and the status event.
func (u *sagaUseCase) newSaga(ctx context.Context, cartID, sagaID string, cart map[string]any) (*domain.SagaInstance, []domain.OutboxEvent) {
	cartJSON, _ := json.Marshal(cart)
	cmdPayload := map[string]any{
		"sagaId": sagaID,
		"items":  cart["items"],
	}
	cmdJSON, _ := json.Marshal(cmdPayload)

	// The originating user (set by the BFF as X-User-ID) is remembered on the
	// saga: provider replies carry none, yet every later command and status
	// event must still reach that user.
	userID, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)

	saga := &domain.SagaInstance{
		ID:          sagaID,
		CartID:      cartID,
		UserID:      userID,
		Status:      domain.SagaStatusInProgress,
		CurrentStep: domain.StepInventory,
		Payload:     cartJSON,
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	return saga, []domain.OutboxEvent{
		newOutboxEvent(ctx, rabbitmq.CmdInventoryResourceReserve, cmdJSON, userID),
		statusEvent(ctx, saga),
	}
}

// start creates the saga of cartID under sagaID (generated when empty) from the cart that load
// returns, unless sagaID already names a saga or the cart has a running one.
func (u *sagaUseCase) start(ctx context.Context, cartID, sagaID string, load func(context.Context) (map[string]any, error)) error {
	if sagaID != "" {
		// Redelivery of a command whose saga was already created, under its own
		// id or as an alias (the saga may have become terminal since).
		if dup, err := u.GetSaga(ctx, sagaID); err != nil || dup != nil {
			return err
		}
	}

	existing, err := u.repo.GetActiveByCartID(ctx, cartID)
	if err != nil {
		return err
	}
	if existing != nil {
		return u.aliasToExisting(ctx, existing, sagaID)
	}

	cart, err := load(ctx)
	if err != nil {
		return err
	}
	if sagaID == "" {
		sagaID = uuid.New().String()
	}
	saga, events := u.newSaga(ctx, cartID, sagaID, cart)

	if err := u.createSaga(ctx, saga, events); err != nil {
		// Only a lost race for the cart's single active slot is folded into the
		// running saga; any other failure is returned so the command is retried.
		if errors.Is(err, domain.ErrActiveSagaExists) {
			if active, lookupErr := u.repo.GetActiveByCartID(ctx, cartID); lookupErr == nil && active != nil {
				return u.aliasToExisting(ctx, active, sagaID)
			}
		}
		return err
	}
	return nil
}

// aliasToExisting folds a repeated checkout into the cart's running saga: the
// caller already holds sagaID, so it is recorded as an alias that resolves to
// the saga that is actually running.
func (u *sagaUseCase) aliasToExisting(ctx context.Context, existing *domain.SagaInstance, sagaID string) error {
	slog.InfoContext(ctx, "Saga already running for cart", "sagaId", existing.ID, "alias", sagaID)
	if sagaID == "" || sagaID == existing.ID {
		return nil
	}
	return u.tm.Run(ctx, func(ctx context.Context) error { return u.repo.CreateAlias(ctx, sagaID, existing.ID) })
}

// inLockedTx runs a saga step handler under a row lock. Replies are delivered at
// least once and consumed concurrently, so the saga is read with SELECT ... FOR
// UPDATE inside the transaction that also writes the new state and its outbox
// events: a second delivery waits, then sees the already transitioned saga and
// takes the handler's idempotent branch. An unknown saga is ignored.
//
// kind names the reply for the late-reply log; attrs are extra log attributes
// (for example the orderId) for a reply that arrives after the saga timed out.
// late, when not nil, builds the compensation for a reply that arrives after the
// saga timed out (see lateCompensation); a nil late means the late reply has no
// side effect to undo.
func (u *sagaUseCase) inLockedTx(ctx context.Context, sagaID string, kind replyKind, attrs []any, step func(context.Context, *domain.SagaInstance) error, late lateCompensation) error {
	return u.tm.Run(ctx, func(ctx context.Context) error {
		saga, err := u.repo.GetForUpdate(ctx, sagaID)
		if err != nil || saga == nil {
			return err
		}
		if saga.Status == domain.SagaStatusTimedOut {
			// A reply that outlived the timeout: the saga was given up on and its
			// compensation queued, so the reply must not revive it.
			return u.handleLateReply(ctx, saga, kind, attrs, late)
		}
		return step(ctx, saga)
	})
}

// lateCompensation builds the outbox event that undoes the side effect of a
// success reply that arrived after its saga TIMED_OUT.
type lateCompensation func(ctx context.Context, saga *domain.SagaInstance) domain.OutboxEvent

// handleLateReply deals with a reply for a TIMED_OUT saga, under the saga's row
// lock. The saga is never changed (TIMED_OUT is terminal). A success reply whose
// provider side effect outlived the timeout (an order was created, a payment was
// authorised) queues its compensation command in the same transaction, and is
// logged at Info; the timeout itself only released the inventory. Replies that
// leave nothing behind (a failure or a decline, or a late reserved or released
// confirmation, whose reservation the timeout's release already covers) are only
// logged at Warn.
//
// A redelivered late reply queues the command again: compensation commands are
// idempotent at the provider and deduplicated there (docs/interfaces).
func (u *sagaUseCase) handleLateReply(ctx context.Context, saga *domain.SagaInstance, kind replyKind, attrs []any, late lateCompensation) error {
	args := append([]any{"sagaId", saga.ID, "replyKind", string(kind), "currentStep", saga.CurrentStep}, attrs...)
	if late == nil {
		slog.WarnContext(ctx, "Ignoring reply for timed-out saga", args...)
		return nil
	}
	evt := late(ctx, saga)
	slog.InfoContext(ctx, "Late reply for timed-out saga; queueing compensation", append(args, "compensation", evt.Topic)...)
	return u.repo.Update(ctx, saga, []domain.OutboxEvent{evt})
}

// replyKind names a saga reply for logging.
type replyKind string

const (
	replyInventoryReserved replyKind = "inventory-reserved"
	replyInventoryFailed   replyKind = "inventory-failed"
	replyPaymentAuthorized replyKind = "payment-authorized"
	replyPaymentDeclined   replyKind = "payment-declined"
	replyInventoryReleased replyKind = "inventory-released"
	replyOrderCreated      replyKind = "order-created"
)

// awaitingStep reports whether the saga is still waiting for a reply to the
// command of step: pending and at that step. Any other saga (finished,
// compensating, or already past the step) has handled the reply before.
func awaitingStep(saga *domain.SagaInstance, step domain.SagaStep) bool {
	return saga.Status.IsPending() && saga.CurrentStep == step
}

// logIgnoredReply records a reply that no longer fits its saga (a redelivery, or a
// reply for a saga that finished or is compensating). The level per reply:
//   - order-created: Error for every saga that is not COMPLETED (FAILED,
//     COMPENSATING, or still pending but not at ORDER_CREATION, e.g. at PAYMENT:
//     an order exists that the saga does not account for); Warn for COMPLETED.
//   - payment-authorized: Error for a saga that is neither pending nor COMPLETED
//     (FAILED, COMPENSATING: a payment is held that the saga does not account
//     for); Warn for COMPLETED and for a pending saga (a redelivery, it already
//     moved on).
//   - every other reply: Warn.
//
// A COMPLETED saga necessarily consumed both replies to get there, so the same
// reply after completion is an at-least-once redelivery. Unlike for a TIMED_OUT
// saga (handleLateReply) nothing is compensated here: the Error is for an operator.
func logIgnoredReply(ctx context.Context, saga *domain.SagaInstance, kind replyKind, attrs []any) {
	args := append([]any{"sagaId", saga.ID, "replyKind", string(kind), "status", string(saga.Status), "currentStep", saga.CurrentStep}, attrs...)
	if saga.Status != domain.SagaStatusCompleted {
		switch kind {
		case replyOrderCreated:
			slog.ErrorContext(ctx, "Order created for a saga that is not awaiting it; order not accounted for", args...)
			return
		case replyPaymentAuthorized:
			if !saga.Status.IsPending() {
				slog.ErrorContext(ctx, "Payment authorized for a saga that is not awaiting it; payment not accounted for", args...)
				return
			}
		}
	}
	slog.WarnContext(ctx, "Ignoring reply that does not fit the saga's state", args...)
}

const (
	// defaultCurrency applies when the cart snapshot carries no totalPriceCurrency.
	defaultCurrency = "EUR"
	// mockPaymentMethodToken is the only token the demo has: there is no payment-method
	// capture flow, and the provider (mock-billing) ignores it.
	mockPaymentMethodToken = "tok_visa_mock"
)

func (u *sagaUseCase) HandleInventoryReserved(ctx context.Context, sagaID string) error {
	return u.inLockedTx(ctx, sagaID, replyInventoryReserved, nil, u.handleInventoryReserved, nil)
}

func (u *sagaUseCase) handleInventoryReserved(ctx context.Context, saga *domain.SagaInstance) error {
	if !awaitingStep(saga, domain.StepInventory) {
		logIgnoredReply(ctx, saga, replyInventoryReserved, nil)
		return nil // Idempotency
	}

	// Transition to Payment
	saga.CurrentStep = domain.StepPayment
	saga.UpdatedAt = time.Now().UTC()

	// Command: Auth Payment
	// Calculate total from Payload (Cart)
	var cart map[string]any
	_ = json.Unmarshal(saga.Payload, &cart)

	// The shape is the one in docs/interfaces/billing.json: amount is {value,currency}.
	rawCurrency, _ := cart["totalPriceCurrency"].(string)
	currency := strings.TrimSpace(rawCurrency)
	if currency == "" {
		currency = defaultCurrency
		slog.WarnContext(ctx, "Cart has no totalPriceCurrency; defaulting the payment currency", "sagaId", saga.ID, "currency", defaultCurrency)
	}
	// With the Pricing service a cart is "Pricing" from a change until Pricing's answer (gap-023):
	// its total is not the gross the customer owes yet, so it is never charged.
	pricing := cart["status"] == "Pricing"
	if amt, ok := cart["totalPriceAmount"].(float64); !ok || amt < 0 || pricing {
		// A cart with no usable total cannot be charged: the provider would only decline the
		// command (InvalidAmount), so fail the PAYMENT step here and compensate (release the
		// reserved inventory) without sending it. Zero is a legal free cart and is sent.
		slog.ErrorContext(ctx, "Cart has no valid totalPriceAmount (or is still being priced); failing the payment step and compensating", "sagaId", saga.ID, "totalPriceAmount", cart["totalPriceAmount"])
		return u.compensate(ctx, saga)
	}
	cmdPayload := map[string]any{
		"sagaId":             saga.ID,
		"amount":             map[string]any{"value": cart["totalPriceAmount"], "currency": currency},
		"paymentMethodToken": mockPaymentMethodToken,
		"description":        "Checkout of cart " + saga.CartID,
	}
	cmdJSON, _ := json.Marshal(cmdPayload)

	events := []domain.OutboxEvent{
		newOutboxEvent(ctx, rabbitmq.CmdPaymentTransactionAuthorize, cmdJSON, saga.UserID),
		statusEvent(ctx, saga),
	}

	return u.repo.Update(ctx, saga, events)
}

func (u *sagaUseCase) HandleInventoryFailed(ctx context.Context, sagaID string) error {
	return u.inLockedTx(ctx, sagaID, replyInventoryFailed, nil, u.handleInventoryFailed, nil)
}

func (u *sagaUseCase) handleInventoryFailed(ctx context.Context, saga *domain.SagaInstance) error {
	if !awaitingStep(saga, domain.StepInventory) {
		logIgnoredReply(ctx, saga, replyInventoryFailed, nil)
		return nil // Idempotency
	}

	saga.Status = domain.SagaStatusFailed
	saga.UpdatedAt = time.Now().UTC()

	// No compensation needed for Inventory Fail (nothing reserved)
	return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga)})
}

func (u *sagaUseCase) HandlePaymentAuthorized(ctx context.Context, sagaID string) error {
	return u.inLockedTx(ctx, sagaID, replyPaymentAuthorized, nil, u.handlePaymentAuthorized, voidTimedOutPayment)
}

func (u *sagaUseCase) handlePaymentAuthorized(ctx context.Context, saga *domain.SagaInstance) error {
	if !awaitingStep(saga, domain.StepPayment) {
		logIgnoredReply(ctx, saga, replyPaymentAuthorized, nil)
		return nil // Idempotency
	}

	// Transition to Order Creation
	saga.CurrentStep = domain.StepOrderCreation
	saga.UpdatedAt = time.Now().UTC()

	// Command: Create Order
	// Pass the full cart payload to Order Management, plus the saga id it must
	// echo in evt.order.management.created so the reply finds this saga.
	cart := map[string]any{}
	_ = json.Unmarshal(saga.Payload, &cart)
	if cart == nil { // a "null" payload
		cart = map[string]any{}
	}
	cart["sagaId"] = saga.ID
	orderJSON, _ := json.Marshal(cart)
	events := []domain.OutboxEvent{
		newOutboxEvent(ctx, rabbitmq.CmdOrderManagementCreate, orderJSON, saga.UserID),
		statusEvent(ctx, saga),
	}

	return u.repo.Update(ctx, saga, events)
}

func (u *sagaUseCase) HandlePaymentDeclined(ctx context.Context, sagaID string) error {
	return u.inLockedTx(ctx, sagaID, replyPaymentDeclined, nil, u.handlePaymentDeclined, nil)
}

func (u *sagaUseCase) handlePaymentDeclined(ctx context.Context, saga *domain.SagaInstance) error {
	if !awaitingStep(saga, domain.StepPayment) {
		// A redelivery (already COMPENSATING) or a late reply (already FAILED):
		// neither may move the saga back or queue a second release.
		logIgnoredReply(ctx, saga, replyPaymentDeclined, nil)
		return nil // Idempotency
	}

	return u.compensate(ctx, saga)
}

// compensate fails the saga's PAYMENT step (the payment was declined, or could not be attempted)
// and starts the compensation: the saga becomes COMPENSATING and the reserved inventory is released.
// HandleInventoryReleased then ends it FAILED. The saga stays at its current step.
func (u *sagaUseCase) compensate(ctx context.Context, saga *domain.SagaInstance) error {
	saga.Status = domain.SagaStatusCompensating
	saga.UpdatedAt = time.Now().UTC()

	// Compensation: Release Inventory
	cmdPayload := map[string]any{
		"sagaId": saga.ID,
		"reason": "PaymentDeclined",
	}
	cmdJSON, _ := json.Marshal(cmdPayload)

	events := []domain.OutboxEvent{
		newOutboxEvent(ctx, rabbitmq.CmdInventoryResourceRelease, cmdJSON, saga.UserID),
		statusEvent(ctx, saga),
	}

	return u.repo.Update(ctx, saga, events)
}

// HandleInventoryReleased completes the compensation: the provider confirmed the
// reserved resource was released, so the COMPENSATING saga ends FAILED. A saga
// in any other state (a redelivered reply, an unknown id) is left untouched.
func (u *sagaUseCase) HandleInventoryReleased(ctx context.Context, sagaID string) error {
	return u.inLockedTx(ctx, sagaID, replyInventoryReleased, nil, u.handleInventoryReleased, nil)
}

func (u *sagaUseCase) handleInventoryReleased(ctx context.Context, saga *domain.SagaInstance) error {
	if saga.Status != domain.SagaStatusCompensating {
		return nil // Idempotency
	}

	saga.Status = domain.SagaStatusFailed
	saga.UpdatedAt = time.Now().UTC()
	return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga)})
}

// HandleOrderCreated completes the saga with the order Order Management created
// and records its id, so the saga query can hand it to the caller.
func (u *sagaUseCase) HandleOrderCreated(ctx context.Context, sagaID, orderID string) error {
	return u.inLockedTx(ctx, sagaID, replyOrderCreated, []any{"orderId", orderID}, func(ctx context.Context, saga *domain.SagaInstance) error {
		return u.handleOrderCreated(ctx, saga, orderID)
	}, func(ctx context.Context, saga *domain.SagaInstance) domain.OutboxEvent {
		return cancelLateOrder(ctx, saga, orderID)
	})
}

func (u *sagaUseCase) handleOrderCreated(ctx context.Context, saga *domain.SagaInstance, orderID string) error {
	if !awaitingStep(saga, domain.StepOrderCreation) {
		logIgnoredReply(ctx, saga, replyOrderCreated, []any{"orderId", orderID})
		return nil // Idempotency
	}

	saga.Status = domain.SagaStatusCompleted
	saga.OrderID = &orderID
	saga.UpdatedAt = time.Now().UTC()

	return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga)})
}

// compensationReasonSagaTimedOut is the reason carried by the compensation commands
// of a timed-out saga: those queued for a success reply that arrived after the
// timeout and the payment void the TimeoutMonitor queues with the release. The value
// is part of the command payload contract (docs/interfaces/billing.json and
// order-management.json) and is one of the reasons the release carries
// (docs/interfaces/inventory.json).
const compensationReasonSagaTimedOut = "SagaTimedOut"

// cancelLateOrder builds cmd.order.management.cancel for an order Order
// Management created after its saga timed out. The orderId comes from the late
// reply: it is not recorded on the saga (TIMED_OUT never completes).
func cancelLateOrder(ctx context.Context, saga *domain.SagaInstance, orderID string) domain.OutboxEvent {
	body, _ := json.Marshal(map[string]any{"sagaId": saga.ID, "orderId": orderID, "reason": compensationReasonSagaTimedOut})
	return newOutboxEvent(ctx, rabbitmq.CmdOrderManagementCancel, body, saga.UserID)
}

// voidTimedOutPayment builds cmd.payment.void for a payment of a timed-out saga:
// one authorised after the timeout (late reply) or possibly held at the timeout
// (the TimeoutMonitor queues it with the release in PAYMENT / ORDER_CREATION).
// Billing keys the authorisation by sagaId, which the reply echoes, so no other
// reference is needed.
func voidTimedOutPayment(ctx context.Context, saga *domain.SagaInstance) domain.OutboxEvent {
	body, _ := json.Marshal(map[string]any{"sagaId": saga.ID, "reason": compensationReasonSagaTimedOut})
	return newOutboxEvent(ctx, rabbitmq.CmdPaymentVoid, body, saga.UserID)
}

func (u *sagaUseCase) GetSaga(ctx context.Context, id string) (*domain.SagaInstance, error) {
	saga, err := u.repo.Get(ctx, id)
	if err != nil || saga != nil {
		return saga, err
	}
	return u.repo.GetByAlias(ctx, id)
}

// newOutboxEvent builds a pending outbox event. Its stored headers follow the GAP-012 contract
// (docs/design/01_architecture_eda.md s.4.2): identity and correlation only, as a JSON object
// with the keys user and X-User-ID (the originating user, when known) and X-Correlation-ID (the
// correlation id of the message being handled, when ctx has one). The outbox worker replays
// exactly those keys, so the published message carries the user to the next service. The caller's
// Authorization bearer token is never stored: the row sits at rest in the database.
func newOutboxEvent(ctx context.Context, topic string, payload []byte, userID string) domain.OutboxEvent {
	e := domain.OutboxEvent{
		ID:        uuid.New().String(),
		Topic:     topic,
		Payload:   payload,
		Status:    "PENDING",
		CreatedAt: time.Now().UTC(),
	}
	headers := map[string]string{}
	if userID != "" {
		headers[rabbitmq.HeaderUser] = userID
		headers[rabbitmq.HeaderUserID] = userID
	}
	if corr, _ := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); corr != "" {
		headers[rabbitmq.HeaderCorrelationID] = corr
	}
	if len(headers) > 0 {
		// Marshalling a map[string]string cannot fail.
		e.Headers, _ = json.Marshal(headers)
	}
	return e
}

// statusEvent is the evt.order.saga.status.changed event for the saga's current
// state, stamped with the saga's user. The BFF binds the order exchange's evt.order.saga.#
// and forwards it to that user's /ws/events connection (sagaId lets the UI pick
// its own order out).
//
// withReason adds the reason (and its detail) a saga failed before it started: a quote handover
// that was refused.
func statusEvent(ctx context.Context, saga *domain.SagaInstance, opts ...func(map[string]any)) domain.OutboxEvent {
	payload := map[string]any{
		"sagaId":      saga.ID,
		"cartId":      saga.CartID,
		"status":      saga.Status,
		"currentStep": saga.CurrentStep,
	}
	if saga.OrderID != nil {
		payload["orderId"] = *saga.OrderID
	}
	for _, o := range opts {
		o(payload)
	}
	body, _ := json.Marshal(payload)
	return newOutboxEvent(ctx, rabbitmq.EvtOrderSagaStatusChanged, body, saga.UserID)
}

func withReason(reason string, detail map[string]any) func(map[string]any) {
	return func(p map[string]any) {
		p["reason"] = reason
		if len(detail) > 0 {
			p["detail"] = detail
		}
	}
}
