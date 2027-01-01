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

	"tmf/pkg/paymenttoken"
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

// StartSaga starts the saga of a cart checkout. paymentMethodToken is the provider token of the
// customer's payment method; the saga keeps it until its PAYMENT step sends it to Account Payment.
// It is empty only for a free cart: for any other the PAYMENT step refuses a saga without a usable
// token (it never falls back to a placeholder).
func (u *sagaUseCase) StartSaga(ctx context.Context, cartID, sagaID, paymentMethodToken string) error {
	return u.start(ctx, cartID, sagaID, paymentMethodToken, u.loadCart(cartID), nil)
}

// StartReferredSaga starts the saga of a checkout whose credit check was referred (decided by the
// BFF's pre-check, which passes the referral in cmd.order.checkout.submit). It is StartSaga with the
// order held: see newSaga.
func (u *sagaUseCase) StartReferredSaga(ctx context.Context, cartID, sagaID, paymentMethodToken string, referral domain.CreditReferral) error {
	return u.start(ctx, cartID, sagaID, paymentMethodToken, u.loadCart(cartID), &referral)
}

func (u *sagaUseCase) loadCart(cartID string) func(context.Context) (map[string]any, error) {
	return func(ctx context.Context) (map[string]any, error) {
		cart, err := u.cartClient.GetCart(ctx, cartID)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch cart: %w", err)
		}
		return cart, nil
	}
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
//     redelivered and nothing is started: it fails closed. A declined customer ends the handover
//     in a FAILED saga with the reason; a referred one starts the saga with its order held for
//     review (see StartReferredSaga), like a referred cart checkout.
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
	gate, err := u.creditGate(ctx, q)
	if err != nil {
		return domain.QuoteHandover{}, err
	}
	if gate.reason != "" {
		return u.rejectQuote(ctx, q, gate.reason, gate.detail)
	}

	// A quote handover has no customer at hand to capture a payment method: its saga has no token,
	// so its PAYMENT step refuses a quote with something to pay (docs/design/04_order_capture_saga.md s.4.2a).
	saga, events := u.newSaga(ctx, q.CartID, q.QuoteID, q.CartSnapshot(), gate.referral, "")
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

// creditOutcome is what Credit Check's decision means for a quote handover: nothing (approved), a
// rejection reason with detail (declined, currency), or a referral (the order is held).
type creditOutcome struct {
	reason   string
	detail   map[string]any
	referral *domain.CreditReferral
}

// creditGate asks Credit Check whether the quote's customer may be ordered for. It returns a
// rejection reason (with detail) for a refusal, a referral for a referred customer (the saga starts
// with its order held), and an error when there is no decision. The quote's currency is sent as is
// (an unset one counts as EUR); a currency Credit Check has no thresholds for is a permanent refusal
// (CREDIT_CURRENCY_UNSUPPORTED), not a retry, as for the BFF.
func (u *sagaUseCase) creditGate(ctx context.Context, q domain.AcceptedQuote) (creditOutcome, error) {
	currency := currencyOrDefault(q.Totals.Currency)
	if u.credit == nil {
		return creditOutcome{}, errors.New("credit check is not configured; refusing to start an order unscored")
	}
	callCtx, cancel := context.WithTimeout(ctx, u.creditTimeout)
	defer cancel()
	res, err := u.credit.Assess(callCtx, domain.CreditRequest{
		CustomerID: q.CustomerID, MonthlyAmount: q.Totals.Gross, Currency: currency, CartID: q.CartID, OrderID: q.QuoteID,
	})
	if errors.Is(err, domain.ErrCreditCurrencyUnsupported) {
		return creditOutcome{reason: domain.QuoteRejectedCreditCurrency, detail: map[string]any{"currency": currency}}, nil
	}
	if err != nil {
		return creditOutcome{}, fmt.Errorf("credit check: %w", err)
	}
	switch res.Decision {
	case domain.CreditApproved:
		return creditOutcome{}, nil
	case domain.CreditDeclined:
		return creditOutcome{reason: domain.QuoteRejectedCreditDeclined, detail: map[string]any{"decision": res.Decision, "reasons": res.Reasons}}, nil
	case domain.CreditReferred:
		return creditOutcome{referral: &domain.CreditReferral{Reasons: res.Reasons}}, nil
	}
	return creditOutcome{}, fmt.Errorf("credit check: unknown decision %q", res.Decision)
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
//
// With a credit referral the saga starts at ORDER_HOLD instead: nothing is reserved or charged
// before a person has reviewed the customer, so the first command asks Order Management to store the
// order held (cmd.order.management.hold: the cart, the sagaId and the referral). The referral is
// kept in the saga's cart payload, which the saga query returns to the UI.
func (u *sagaUseCase) newSaga(ctx context.Context, cartID, sagaID string, cart map[string]any, referral *domain.CreditReferral, paymentMethodToken string) (*domain.SagaInstance, []domain.OutboxEvent) {
	if referral != nil {
		reasons := referral.Reasons
		if reasons == nil {
			reasons = []string{}
		}
		held := make(map[string]any, len(cart)+1)
		for k, v := range cart {
			held[k] = v
		}
		held["creditReferral"] = map[string]any{"reasons": reasons}
		cart = held
	}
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
		// Kept beside the cart, not in it: the cart payload goes to Order Management and to the saga query.
		PaymentMethodToken: paymentMethodToken,
	}
	if referral != nil {
		saga.CurrentStep = domain.StepOrderHold
		held := map[string]any{}
		_ = json.Unmarshal(cartJSON, &held)
		held["sagaId"] = sagaID
		holdJSON, _ := json.Marshal(held)
		return saga, []domain.OutboxEvent{
			newOutboxEvent(ctx, rabbitmq.CmdOrderManagementHold, holdJSON, userID),
			statusEvent(ctx, saga),
		}
	}
	return saga, []domain.OutboxEvent{
		newOutboxEvent(ctx, rabbitmq.CmdInventoryResourceReserve, cmdJSON, userID),
		statusEvent(ctx, saga),
	}
}

// start creates the saga of cartID under sagaID (generated when empty) from the cart that load
// returns (held for review when referral is set), unless sagaID already names a saga or the cart
// has a running one.
func (u *sagaUseCase) start(ctx context.Context, cartID, sagaID, paymentMethodToken string, load func(context.Context) (map[string]any, error), referral *domain.CreditReferral) error {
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
	saga, events := u.newSaga(ctx, cartID, sagaID, cart, referral, paymentMethodToken)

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
	replyOrderHeld         replyKind = "order-held"
	replyOrderReviewed     replyKind = "order-reviewed"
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
		return u.compensate(ctx, saga, domain.FailurePaymentNotAttempted, "")
	}
	// The amount is the recurring gross only (the one-time fee is not added: gap-008-onetime-fee-payment),
	// in whole cents: the provider never rounds an amount, and a float sum can carry noise.
	amount := math.Round(cart["totalPriceAmount"].(float64)*100) / 100
	cmdPayload := map[string]any{
		"sagaId":      saga.ID,
		"amount":      map[string]any{"value": amount, "currency": currency},
		"description": "Checkout of cart " + saga.CartID,
	}
	// The customer's payment method, as the provider's hosted capture issued it (payment-gateway.md
	// s.2.1): sent with every charge and never replaced by a placeholder. A free cart charges
	// nothing, so it needs and sends none.
	if amount > 0 {
		if err := paymenttoken.Validate(saga.PaymentMethodToken); err != nil {
			slog.ErrorContext(ctx, "Checkout has no usable payment method token; failing the payment step and compensating",
				"sagaId", saga.ID, "reason", err.Error(), "paymentMethod", paymenttoken.Mask(saga.PaymentMethodToken))
			reason := domain.DeclinePaymentMethodInvalid
			if errors.Is(err, paymenttoken.ErrMissing) {
				reason = domain.DeclinePaymentMethodMissing
			}
			return u.compensate(ctx, saga, domain.FailurePaymentNotAttempted, reason)
		}
		cmdPayload["paymentMethodToken"] = saga.PaymentMethodToken
	}
	// The command carries it from here: the saga needs it no longer.
	saga.PaymentMethodToken = ""
	// Account Payment books the payment on the customer's billing account, so the command names the
	// customer. The saga id is the provider's idempotency key.
	if customerID := paymentCustomerID(saga, cart); customerID != "" {
		cmdPayload["customerId"] = customerID
	}
	cmdJSON, _ := json.Marshal(cmdPayload)

	events := []domain.OutboxEvent{
		newOutboxEvent(ctx, rabbitmq.CmdPaymentTransactionAuthorize, cmdJSON, saga.UserID),
		statusEvent(ctx, saga),
	}

	return u.repo.Update(ctx, saga, events)
}

// paymentCustomerID is the customer whose billing account a saga's payment is booked on: the one on
// the cart snapshot (the checkout does not fill the saga's own customer column), else that column.
func paymentCustomerID(saga *domain.SagaInstance, cart map[string]any) string {
	if id, _ := cart["customerId"].(string); strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}
	if saga.CustomerID != nil {
		return strings.TrimSpace(*saga.CustomerID)
	}
	return ""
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
	saga.History = appendHistory(saga.History, map[string]any{"at": saga.UpdatedAt, "event": "inventory-failed", "reason": domain.FailureInventoryUnavailable})

	// No inventory compensation needed for Inventory Fail (nothing reserved); a resumed saga's
	// order (it exists since the review) is cancelled.
	events := []domain.OutboxEvent{statusEvent(ctx, saga, withReason(domain.FailureInventoryUnavailable, nil))}
	events = append(events, cancelOrderIfAny(ctx, saga, "InventoryFailed")...)
	return u.repo.Update(ctx, saga, events)
}

func (u *sagaUseCase) HandlePaymentAuthorized(ctx context.Context, sagaID string) error {
	return u.inLockedTx(ctx, sagaID, replyPaymentAuthorized, nil, u.handlePaymentAuthorized, voidTimedOutPayment)
}

func (u *sagaUseCase) handlePaymentAuthorized(ctx context.Context, saga *domain.SagaInstance) error {
	if !awaitingStep(saga, domain.StepPayment) {
		logIgnoredReply(ctx, saga, replyPaymentAuthorized, nil)
		return nil // Idempotency
	}

	saga.CurrentStep = domain.StepOrderCreation
	saga.UpdatedAt = time.Now().UTC()

	// A saga resumed from a held order (credit review) already has its order: nothing is created,
	// the payment is the last step.
	if saga.OrderID != nil {
		saga.Status = domain.SagaStatusCompleted
		return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga)})
	}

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

// HandlePaymentDeclined fails the PAYMENT step of the saga. reason is the decline reason of the
// provider's reply; one that is missing or not code-shaped is dropped (see
// domain.NormalizeDeclineReason) and the saga fails PAYMENT_FAILED all the same.
func (u *sagaUseCase) HandlePaymentDeclined(ctx context.Context, sagaID, reason string) error {
	return u.inLockedTx(ctx, sagaID, replyPaymentDeclined, nil, func(ctx context.Context, saga *domain.SagaInstance) error {
		return u.handlePaymentDeclined(ctx, saga, reason)
	}, nil)
}

func (u *sagaUseCase) handlePaymentDeclined(ctx context.Context, saga *domain.SagaInstance, declineReason string) error {
	if !awaitingStep(saga, domain.StepPayment) {
		// A redelivery (already COMPENSATING) or a late reply (already FAILED):
		// neither may move the saga back or queue a second release.
		logIgnoredReply(ctx, saga, replyPaymentDeclined, nil)
		return nil // Idempotency
	}

	return u.compensate(ctx, saga, domain.FailurePaymentFailed, domain.NormalizeDeclineReason(declineReason))
}

// compensate fails the saga's PAYMENT step (reason: FailurePaymentFailed for a decline,
// FailurePaymentNotAttempted for a cart total that cannot be charged; declineReason is the
// provider's decline code, recorded in the history next to it, empty when there is none)
// and starts the compensation: the saga becomes COMPENSATING and the reserved inventory is released.
// HandleInventoryReleased then ends it FAILED. The saga stays at its current step.
func (u *sagaUseCase) compensate(ctx context.Context, saga *domain.SagaInstance, reason, declineReason string) error {
	saga.PaymentMethodToken = "" // no payment will be attempted any more
	saga.Status = domain.SagaStatusCompensating
	saga.UpdatedAt = time.Now().UTC()
	entry := map[string]any{"at": saga.UpdatedAt, "event": "payment-failed", "reason": reason}
	if declineReason != "" {
		entry["declineReason"] = declineReason
	}
	saga.History = appendHistory(saga.History, entry)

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
	events = append(events, cancelOrderIfAny(ctx, saga, "PaymentDeclined")...)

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
	// The reason the compensation was started for (history), so the FAILED event carries it too.
	return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga, failedWithReason(saga)...)})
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

// HandleOrderHeld records the order Order Management stored held for a referred checkout and
// leaves the saga HELD, waiting for the operator's review. A reply for a TIMED_OUT saga cancels
// the late order, like a late created reply.
func (u *sagaUseCase) HandleOrderHeld(ctx context.Context, sagaID, orderID string) error {
	return u.inLockedTx(ctx, sagaID, replyOrderHeld, []any{"orderId", orderID}, func(ctx context.Context, saga *domain.SagaInstance) error {
		return u.handleOrderHeld(ctx, saga, orderID)
	}, func(ctx context.Context, saga *domain.SagaInstance) domain.OutboxEvent {
		return cancelLateOrder(ctx, saga, orderID)
	})
}

func (u *sagaUseCase) handleOrderHeld(ctx context.Context, saga *domain.SagaInstance, orderID string) error {
	if !awaitingStep(saga, domain.StepOrderHold) {
		args := []any{"sagaId", saga.ID, "orderId", orderID, "status", string(saga.Status), "currentStep", saga.CurrentStep}
		if saga.OrderID != nil && *saga.OrderID == orderID {
			slog.WarnContext(ctx, "Ignoring a repeated held reply", args...)
		} else {
			slog.ErrorContext(ctx, "Order held for a saga that is not awaiting it; order not accounted for", args...)
		}
		return nil // Idempotency
	}

	saga.Status = domain.SagaStatusHeld
	saga.OrderID = &orderID
	saga.UpdatedAt = time.Now().UTC()
	saga.History = appendHistory(saga.History, map[string]any{"at": saga.UpdatedAt, "event": domain.HistoryCreditReviewHeld, "orderId": orderID})
	notifyOperator(ctx, saga, orderID)
	return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga)})
}

// notifyOperator tells the operator an order waits for their review: a WARN record (a level an alert
// can match) with domain.OperatorReviewLogMessage, the saga and order ids, the customer and the
// referral's reason codes. The saga keeps the customer and the reasons in its cart payload.
func notifyOperator(ctx context.Context, saga *domain.SagaInstance, orderID string) {
	slog.WarnContext(ctx, domain.OperatorReviewLogMessage, referralLogAttrs(saga, orderID)...)
}

// referralLogAttrs are the log attributes of a held order: sagaId, orderId, customerId and reasons.
func referralLogAttrs(saga *domain.SagaInstance, orderID string) []any {
	var cart struct {
		CustomerID     string `json:"customerId"`
		CreditReferral struct {
			Reasons []string `json:"reasons"`
		} `json:"creditReferral"`
	}
	_ = json.Unmarshal(saga.Payload, &cart)
	// The customer is on the cart snapshot (the saga's own customer column is not filled by the checkout).
	customerID := cart.CustomerID
	if customerID == "" && saga.CustomerID != nil {
		customerID = *saga.CustomerID
	}
	return []any{"sagaId", saga.ID, "orderId", orderID, "customerId", customerID, "reasons", cart.CreditReferral.Reasons}
}

// HandleOrderReviewed applies the operator's decision on a HELD saga's order, as Order Management
// answered it: an approval resumes the saga at INVENTORY (the order exists and is inProgress, so no
// order is created later), a rejection ends it FAILED (nothing was reserved or charged, and the order
// is already rejected), and a conflict (the order is no longer held) ends it FAILED too. Only result applied, already_applied or conflict acts (an at-least-once answer may repeat);
// the saga moves only out of HELD, so a repeat after the resume is a no-op.
func (u *sagaUseCase) HandleOrderReviewed(ctx context.Context, sagaID, orderID, decision, result, reason string) error {
	return u.inLockedTx(ctx, sagaID, replyOrderReviewed, []any{"orderId", orderID, "decision", decision, "result", result}, func(ctx context.Context, saga *domain.SagaInstance) error {
		return u.handleOrderReviewed(ctx, saga, orderID, decision, result, reason)
	}, nil)
}

func (u *sagaUseCase) handleOrderReviewed(ctx context.Context, saga *domain.SagaInstance, orderID, decision, result, reason string) error {
	args := []any{"sagaId", saga.ID, "orderId", orderID, "decision", decision, "result", result, "status", string(saga.Status)}
	conflict := result == orderResultConflict
	if result != orderResultApplied && result != orderResultAlreadyApplied && !conflict {
		slog.WarnContext(ctx, "Credit review not applied by Order Management; saga unchanged", args...)
		return nil
	}
	if saga.Status != domain.SagaStatusHeld {
		slog.WarnContext(ctx, "Ignoring a review answer for a saga that is not held", args...)
		return nil // Idempotency: a repeated answer after the resume
	}
	if saga.OrderID == nil || *saga.OrderID != orderID {
		slog.ErrorContext(ctx, "Review answer names an order other than the saga's held order; saga unchanged", args...)
		return nil
	}
	now := time.Now().UTC()
	saga.UpdatedAt = now
	if conflict {
		// The order is no longer held, so no review can resume this saga: end it rather than let it
		// hold the cart's single active slot forever. The order is Order Management's to settle
		// (it was cancelled or decided there), so nothing is compensated.
		saga.Status = domain.SagaStatusFailed
		saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": "credit-review-conflict", "reason": domain.CreditReviewConflict, "orderId": orderID, "decision": decision})
		slog.ErrorContext(ctx, "Credit review conflicts with the order's state; saga failed", args...)
		return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga, withReason(domain.CreditReviewConflict, nil))})
	}
	switch decision {
	case orderDecisionApproved:
		saga.Status = domain.SagaStatusInProgress
		saga.CurrentStep = domain.StepInventory
		saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": "credit-review-approved", "orderId": orderID})
		var cart map[string]any
		_ = json.Unmarshal(saga.Payload, &cart)
		cmdJSON, _ := json.Marshal(map[string]any{"sagaId": saga.ID, "items": cart["items"]})
		slog.InfoContext(ctx, "Credit review approved; resuming the saga at INVENTORY", args...)
		return u.repo.Update(ctx, saga, []domain.OutboxEvent{
			newOutboxEvent(ctx, rabbitmq.CmdInventoryResourceReserve, cmdJSON, saga.UserID),
			statusEvent(ctx, saga),
		})
	case orderDecisionRejected:
		saga.Status = domain.SagaStatusFailed
		entries := historyEntries(saga.History)
		if hasHistoryEvent(entries, domain.HistoryCreditReviewExpiryRequested) && reason == domain.ExpiryReason(expiryRef(entries)) {
			// The saga monitor rejected the order because nobody reviewed it in time: the mark
			// and the reason carrying the mark's random ref say so; an operator's free text,
			// even "review expired", cannot carry the ref.
			saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": "credit-review-expired", "reason": domain.CreditReviewExpired, "orderId": orderID})
			slog.InfoContext(ctx, "Credit review expired; saga failed", args...)
			return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga, withReason(domain.CreditReviewExpired, nil))})
		}
		saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": "credit-review-rejected", "reason": domain.CreditReviewRejected, "orderId": orderID})
		slog.InfoContext(ctx, "Credit review rejected; saga failed", args...)
		return u.repo.Update(ctx, saga, []domain.OutboxEvent{statusEvent(ctx, saga, withReason(domain.CreditReviewRejected, nil))})
	}
	slog.ErrorContext(ctx, "Review answer with an unknown decision; saga unchanged", args...)
	return nil
}

// The review answer's vocabulary (docs/interfaces/order-management.json, evt.order.management.reviewed).
const (
	orderDecisionApproved     = "approved"
	orderDecisionRejected     = "rejected"
	orderResultApplied        = "applied"
	orderResultAlreadyApplied = "already_applied"
	orderResultConflict       = "conflict"
)

// appendHistory adds an entry to a saga's history (a JSON array; nil or unreadable counts as empty).
func appendHistory(history json.RawMessage, entry map[string]any) json.RawMessage {
	var entries []map[string]any
	_ = json.Unmarshal(history, &entries)
	out, _ := json.Marshal(append(entries, entry))
	return out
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
	return cancelOrder(ctx, saga, orderID, compensationReasonSagaTimedOut)
}

// cancelOrder builds cmd.order.management.cancel {sagaId, orderId, reason}.
func cancelOrder(ctx context.Context, saga *domain.SagaInstance, orderID, reason string) domain.OutboxEvent {
	body, _ := json.Marshal(map[string]any{"sagaId": saga.ID, "orderId": orderID, "reason": reason})
	return newOutboxEvent(ctx, rabbitmq.CmdOrderManagementCancel, body, saga.UserID)
}

// cancelOrderIfAny is the cancel of the order a saga already has, as a list so a caller can append
// it: the order of a saga resumed from a held credit review exists (inProgress) while the later steps
// run, so a saga that fails or times out after the review must not leave it behind. An ordinary
// saga records its order only when it completes, so it has none to cancel.
func cancelOrderIfAny(ctx context.Context, saga *domain.SagaInstance, reason string) []domain.OutboxEvent {
	if saga.OrderID == nil {
		return nil
	}
	return []domain.OutboxEvent{cancelOrder(ctx, saga, *saga.OrderID, reason)}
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

// failedWithReason is the status event options of a saga that just ended FAILED: its failure reason
// (from the history) and, for a declined payment, the decline code as detail.declineReason. None for a
// history that names no reason.
func failedWithReason(saga *domain.SagaInstance) []func(map[string]any) {
	reason := saga.FailureReason()
	if reason == "" {
		return nil
	}
	var detail map[string]any
	if decline := saga.DeclineReason(); decline != "" {
		detail = map[string]any{"declineReason": decline}
	}
	return []func(map[string]any){withReason(reason, detail)}
}

func withReason(reason string, detail map[string]any) func(map[string]any) {
	return func(p map[string]any) {
		p["reason"] = reason
		if len(detail) > 0 {
			p["detail"] = detail
		}
	}
}
