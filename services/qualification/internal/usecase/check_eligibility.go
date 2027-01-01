package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

type CheckEligibility struct {
	gisClient     ports.GISClient
	invClient     ports.InventoryClient
	catalogClient ports.CatalogClient
	sessions      ports.SessionRepository
	outbox        ports.OutboxRepository
	tm            ports.TransactionManager
	pricingCalc   *PricingCalculator
	logger        *slog.Logger
}

func NewCheckEligibility(
	gis ports.GISClient,
	inv ports.InventoryClient,
	cat ports.CatalogClient,
	sessions ports.SessionRepository,
	outbox ports.OutboxRepository,
	tm ports.TransactionManager,
	catalogPricing ports.CatalogPricingClient,
	logger *slog.Logger,
) *CheckEligibility {
	pricingCalc := NewPricingCalculator(catalogPricing)

	return &CheckEligibility{
		gisClient:     gis,
		invClient:     inv,
		catalogClient: cat,
		sessions:      sessions,
		outbox:        outbox,
		tm:            tm,
		pricingCalc:   pricingCalc,
		logger:        logger,
	}
}

func (uc *CheckEligibility) Execute(ctx context.Context, cmd domain.CheckEligibilityCommand) error {
	logger := uc.logger.With("correlation_id", cmd.CorrelationID, "city", cmd.Address.City)
	logger.Info("Starting eligibility check")

	// Create a child context with timeout if not already present (failsafe)
	// Ideally the caller sets the timeout, but we enforce a max here.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	g, groupCtx := errgroup.WithContext(ctx)

	// Results containers
	var (
		gisResult     domain.GISResult
		freePorts     int
		catalogOffers []domain.EligibleCategory
		mu            sync.Mutex // Protects catalogOffers if appended concurrently (though here we just assign)
	)

	// 1. Scatter: Async Queries

	// Query GIS
	g.Go(func() error {
		var err error
		gisResult, err = uc.gisClient.CheckPolygon(groupCtx, cmd.Address)
		if err != nil {
			logger.Error("GIS Check failed", "error", err)
			return err
		}
		return nil
	})

	// Query Inventory
	g.Go(func() error {
		var err error
		freePorts, err = uc.invClient.GetPortCapacity(groupCtx, cmd.Address)
		if err != nil {
			logger.Error("Inventory Check failed", "error", err)
			return err
		}
		return nil
	})

	// Query Catalog
	g.Go(func() error {
		var err error
		// Logic: If filter is provided, use it. Else default to "Fiber".
		category := "Fiber"
		if len(cmd.CategoryFilter) > 0 {
			category = cmd.CategoryFilter[0] // Simplify for now
		}

		offers, err := uc.catalogClient.GetOffersByCategory(groupCtx, category)
		if err != nil {
			logger.Error("Catalog Check failed", "error", err)
			return err
		}

		mu.Lock()
		catalogOffers = offers
		mu.Unlock()
		return nil
	})

	// Wait for gathered results
	if err := g.Wait(); err != nil {
		logger.Error("Scatter-Gather failed", "error", err)
		result := domain.EligibilityResult{
			Status:               domain.StatusError,
			UnavailabilityReason: fmt.Sprintf("System Dependency Failed: %v", err),
		}
		var session *domain.QualificationSession
		if cmd.SessionID != "" {
			session = &domain.QualificationSession{
				ID:         cmd.SessionID,
				CustomerID: cmd.CustomerID,
				Address:    cmd.Address,
				Status:     string(domain.StatusError),
				CreatedAt:  time.Now().UTC(),
				ExpiresAt:  time.Now().UTC().Add(24 * time.Hour),
			}
			result.SessionID = cmd.SessionID
		}
		return uc.saveResult(ctx, logger, cmd, session, result)
	}

	// 2. Logic: Rule Engine
	isQualified := false
	var eligible []domain.EligibleCategory
	var reason string
	var constraint string // human-readable per-offer reason

	if gisResult.InFootprint {
		if freePorts > 0 {
			isQualified = true
			eligible = catalogOffers
		} else {
			reason = "No network capacity available"
			constraint = domain.ConstraintNoFreePorts
		}
	} else if gisResult.Reason == domain.GISReasonInvalidAddress {
		// TMF673 address validation: an address that does not validate is reported as such,
		// not as a footprint miss (a TMF679 unavailability reason the customer can act on).
		reason = domain.ConstraintInvalidAddress
		constraint = domain.ConstraintInvalidAddress
	} else {
		reason = "Address outside service area"
		constraint = domain.ConstraintOutsideServiceArea
	}

	// Every catalog offer is returned: QUALIFIED when the address can take it,
	// NOT_AVAILABLE with constraints otherwise (never silently dropped), so the
	// UI can explain why an offer cannot be ordered.
	// Every offer carries the catalog base price, authenticated or not: customer-tier discounts
	// and tax are applied by services/pricing when the cart is priced (qualification only decides
	// eligibility).
	var qualifiedOffers []domain.QualifiedOffer
	for _, category := range catalogOffers {
		price, err := uc.pricingCalc.CalculateGenericPrice(ctx, category.ID)
		offer := domain.QualifiedOffer{
			OfferingID:   category.ID,
			OfferingName: category.Name,
			PriceType:    domain.PriceTypeGeneric,
			Eligibility:  domain.EligibilityQualified,
		}
		if !isQualified {
			offer.Eligibility = domain.EligibilityNotAvailable
			offer.Constraints = []string{constraint}
		}
		if err != nil {
			logger.Warn("Failed to calculate price", "offeringId", category.ID, "priceType", domain.PriceTypeGeneric, "error", err)
			offer.Eligibility = domain.EligibilityNotAvailable
			offer.Constraints = append(offer.Constraints, domain.ConstraintPricingUnavailable)
		} else {
			offer.Price = *price
		}
		qualifiedOffers = append(qualifiedOffers, offer)
	}

	// A session is Qualified only if at least one offer is orderable: an address
	// that qualifies but whose every offer failed pricing (or that has no offers)
	// is downgraded, so the cart and the UI never see a Qualified session with
	// nothing to order.
	if isQualified && !slices.ContainsFunc(qualifiedOffers, func(o domain.QualifiedOffer) bool {
		return o.Eligibility == domain.EligibilityQualified
	}) {
		isQualified = false
		eligible = nil
		reason = domain.ReasonNoOrderableOffer
	}

	status := domain.StatusQualified
	if !isQualified {
		status = domain.StatusUnqualified
	}
	logger.Info("Eligibility determined", "status", status, "reason", reason)

	// Always persist the session so async callers can poll for the result.
	// Use cmd.SessionID if the caller pre-generated one (async flow).
	sessionID := cmd.SessionID
	if sessionID == "" {
		sessionID = deriveSessionID(cmd.CorrelationID)
		if cmd.CorrelationID == "" {
			// Nothing stable to derive from: a redelivery of this command will create
			// a second session and event (see docs/design/02_qualification_flow.md).
			logger.Warn("Command has neither sessionId nor correlationId; a redelivery will duplicate the session and event", "sessionId", sessionID)
		}
	}
	session := &domain.QualificationSession{
		ID:              sessionID,
		CustomerID:      cmd.CustomerID,
		Address:         cmd.Address,
		QualifiedOffers: qualifiedOffers,
		Status:          string(status),
		CreatedAt:       time.Now().UTC(),
		ExpiresAt:       time.Now().UTC().Add(24 * time.Hour),
	}

	result := domain.EligibilityResult{
		Status:               status,
		SessionID:            session.ID,
		EligibleCategories:   eligible,
		QualifiedOffers:      qualifiedOffers,
		UnavailabilityReason: reason,
	}

	// 3. Persist the session and the evt.qual.checked outbox event atomically;
	// the outbox worker relays the event to the broker.
	return uc.saveResult(ctx, logger, cmd, session, result)
}

// saveResult enriches the result and writes session + outbox event in one
// transaction (opened here, the use case owns it). Nothing is published directly: a crash after the commit cannot
// lose the event, and a failed transaction leaves neither row behind.
func (uc *CheckEligibility) saveResult(ctx context.Context, logger *slog.Logger, cmd domain.CheckEligibilityCommand, session *domain.QualificationSession, result domain.EligibilityResult) error {
	result.QualificationID = uuid.New().String()
	result.CorrelationID = cmd.CorrelationID

	// Marshalling a plain struct of strings, numbers and slices cannot fail.
	payload, _ := json.Marshal(result)
	headers := outboxHeaders(ctx, cmd.CorrelationID)

	event := domain.OutboxEvent{
		ID:         uuid.New().String(),
		RoutingKey: domain.RoutingKeyEligibilityChecked,
		Payload:    payload,
		Headers:    headers,
		Status:     domain.OutboxStatusPending,
		CreatedAt:  time.Now().UTC(),
	}

	// Persist even when the scatter-gather deadline already expired, but bound it.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := uc.tm.Run(saveCtx, func(ctx context.Context) error { return uc.store(ctx, session, event) }); err != nil {
		logger.Error("Failed to persist eligibility result", "error", err)
		if errors.Is(err, domain.ErrSessionConflict) {
			// A different request reusing the session id: retrying cannot help.
			return rabbitmq.Permanent(fmt.Errorf("persist eligibility result: %w", err))
		}
		return fmt.Errorf("persist eligibility result: %w", err)
	}
	if session != nil {
		logger.Info("Created qualification session", "sessionId", session.ID)
	}
	return nil
}

// store writes the session (when non-nil) and the outbox event on the transaction in ctx. It is
// idempotent on the session ID: if the session already exists, the earlier commit also stored
// the event (only the ack was lost), so nothing more is written.
func (uc *CheckEligibility) store(ctx context.Context, session *domain.QualificationSession, event domain.OutboxEvent) error {
	if session != nil {
		inserted, err := uc.sessions.CreateIfAbsent(ctx, session)
		if errors.Is(err, domain.ErrCustomerErased) {
			// A late command of an erased customer (PERSONAL_DATA.md s.4.5): neither the session (it
			// holds the typed address) nor its event is stored, and the command is acknowledged.
			uc.logger.Info("Dropped an eligibility result for an erased customer")
			return nil
		}
		if err != nil || !inserted {
			return err
		}
	}
	return uc.outbox.Add(ctx, event)
}

// outboxHeaders captures propagation metadata only. The Authorization bearer
// token is deliberately never stored in the outbox (GAP-012).
func outboxHeaders(ctx context.Context, correlationID string) json.RawMessage {
	headers := map[string]string{}
	if correlationID != "" {
		headers[rabbitmq.HeaderCorrelationID] = correlationID
	}
	if user, ok := ctx.Value(rabbitmq.ContextKeyUser).(string); ok && user != "" {
		headers[rabbitmq.HeaderUser] = erasure.CanonicalCustomerID(user)
	}
	if uid, ok := ctx.Value(rabbitmq.ContextKeyUserID).(string); ok && uid != "" {
		headers[rabbitmq.HeaderUserID] = erasure.CanonicalCustomerID(uid)
	}
	// Marshalling a map[string]string cannot fail.
	b, _ := json.Marshal(headers)
	return b
}

// sessionIDNamespace scopes the UUIDv5 session ids derived from correlation ids.
var sessionIDNamespace = uuid.MustParse("6f1d2c3a-5b7e-4c19-9a52-3e8a0c7d4b11")

// deriveSessionID returns the session id for a command that carries none. It is
// a UUIDv5 of the correlation id, so a redelivery of the same message (same
// correlation id) maps to the same session and the stored result stays idempotent. Without
// a correlation id there is nothing stable to derive from, so a random id is used.
func deriveSessionID(correlationID string) string {
	if correlationID == "" {
		return uuid.New().String()
	}
	return uuid.NewSHA1(sessionIDNamespace, []byte(correlationID)).String()
}
