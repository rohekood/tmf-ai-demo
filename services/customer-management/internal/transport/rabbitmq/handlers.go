package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"

	amqp "github.com/rabbitmq/amqp091-go"
)

// PartyChecker validates a party's existence and status before customer onboarding.
type PartyChecker interface {
	// CheckParty verifies the party exists and is usable and returns its type (Individual or
	// Organization, "" when unknown).
	CheckParty(ctx context.Context, partyID string) (string, error)
}

// Eraser carries out erasure requests (internal/privacy.Service): Record writes the durable intent
// after the existence check and returns the request id, Process appends the request to the erasure
// journal and deletes the customer. Process is retried by a worker independent of the caller.
type Eraser interface {
	Record(ctx context.Context, customerID, requestedBy string) (requestID string, err error)
	Process(ctx context.Context, requestID string) error
}

// errErasureUnavailable is what an erasure fails with while no Eraser is wired: it must fail, never
// fall back to a delete that skips the journal and the audit redaction.
var errErasureUnavailable = errors.New("erasure is not configured")

type unavailableEraser struct{}

func (unavailableEraser) Record(context.Context, string, string) (string, error) {
	return "", errErasureUnavailable
}

func (unavailableEraser) Process(context.Context, string) error { return errErasureUnavailable }

// Handlers manages command and query handling
type Handlers struct {
	repo           domain.Repository
	publisher      rabbitmq.Publisher
	tm             domain.TransactionManager
	eventPublisher domain.EventPublisher
	partyChecker   PartyChecker
	eraser         Eraser
}

func NewHandlers(repo domain.Repository, publisher rabbitmq.Publisher, tm domain.TransactionManager, eventPublisher domain.EventPublisher) *Handlers {
	return &Handlers{
		repo:           repo,
		publisher:      publisher,
		tm:             tm,
		eventPublisher: eventPublisher,
		eraser:         unavailableEraser{},
	}
}

// WithPartyChecker injects the optional party checker dependency.
func (h *Handlers) WithPartyChecker(c PartyChecker) *Handlers {
	h.partyChecker = c
	return h
}

// WithEraser injects the erasure service that cmd.customer.delete and a party deletion run through.
func (h *Handlers) WithEraser(e Eraser) *Handlers {
	h.eraser = e
	return h
}

// Payloads

type OnboardCustomerPayload struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	PartyID         string               `json:"partyId"`
	PartyType       string               `json:"partyType"`
	EngagedParty    *EngagedPartyDTO     `json:"engagedParty"`
	Accounts        []CustomerAccountDTO `json:"accounts"`
	CreditProfiles  []CreditProfileDTO   `json:"creditProfiles"`
	ContactMediums  []ContactMediumDTO   `json:"contactMediums"`
	Characteristics []CharacteristicDTO  `json:"characteristics"`
	PrivacyConsents []PrivacyConsentDTO  `json:"privacyConsents"`
	RelatedParties  []RelatedPartyDTO    `json:"relatedParties"`
	PaymentMethods  []PaymentMethodDTO   `json:"paymentMethods"`
	MarketSegments  []MarketSegmentDTO   `json:"marketSegments"`
}

// EngagedPartyDTO is the TMF629 engagedParty reference {id, @referredType, href?}. href is
// accepted and ignored: the reference is rebuilt from the stored party id and type.
type EngagedPartyDTO struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType"`
	Href         string `json:"href"`
}

// resolveEngagedParty merges the TMF629 engagedParty with the flat partyId and partyType fields
// older callers send. Both spellings may be given when they agree; a conflict is invalid. A
// non-empty type must be Individual or Organization.
func resolveEngagedParty(ep *EngagedPartyDTO, flatID, flatType string) (id, partyType string, err error) {
	id, partyType = flatID, flatType
	if ep != nil {
		if ep.ID == "" {
			return "", "", fmt.Errorf("engagedParty.id is required: %w", domain.ErrInvalidPayload)
		}
		if flatID != "" && flatID != ep.ID {
			return "", "", fmt.Errorf("partyId conflicts with engagedParty.id: %w", domain.ErrInvalidPayload)
		}
		if flatType != "" && ep.ReferredType != "" && flatType != ep.ReferredType {
			return "", "", fmt.Errorf("partyType conflicts with engagedParty.@referredType: %w", domain.ErrInvalidPayload)
		}
		id = ep.ID
		if ep.ReferredType != "" {
			partyType = ep.ReferredType
		}
	}
	if partyType != "" && !domain.ValidPartyType(partyType) {
		return "", "", fmt.Errorf("%q: %w", partyType, domain.ErrInvalidReferredType)
	}
	return id, partyType, nil
}

// reconcilePartyType settles the type of a party reference: a type given must equal the type
// Party Management reports (actual, when known) and the type already stored for that same party id
// (stored, when known); a missing type is filled from them. A party id never changes type.
func reconcilePartyType(given, actual, stored string) (string, error) {
	for _, known := range []string{actual, stored} {
		if known == "" {
			continue
		}
		if given == "" {
			given = known
		} else if given != known {
			return "", domain.ErrPartyTypeMismatch
		}
	}
	return given, nil
}

type CustomerAccountDTO struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	AccountStatus string `json:"accountStatus"`
	AccountType   string `json:"accountType"`
	BillFormat    string `json:"billFormat"`
	BillingCycle  string `json:"billingCycle"`
}

type CreditProfileDTO struct {
	ID              string `json:"id"`
	CreditRiskScore int    `json:"creditRiskScore"`
	CreditScore     int    `json:"creditScore"`
}

type ContactMediumDTO struct {
	ID              string `json:"id"`
	MediumType      string `json:"mediumType"`
	Preferred       bool   `json:"preferred"`
	Value           string `json:"value"`
	Street1         string `json:"street1"`
	Street2         string `json:"street2"`
	City            string `json:"city"`
	StateOrProvince string `json:"stateOrProvince"`
	Postcode        string `json:"postcode"`
	Country         string `json:"country"`
}

type CharacteristicDTO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Value     string `json:"value"`
	ValueType string `json:"valueType"`
}

type PrivacyConsentDTO struct {
	ID            string `json:"id"`
	ConsentType   string `json:"consentType"`
	Status        string `json:"status"`
	ValidForStart string `json:"validForStart"`
}

type RelatedPartyDTO struct {
	ID             string `json:"id"`
	RelatedPartyID string `json:"relatedPartyId"`
	Role           string `json:"role"`
	Name           string `json:"name"`
	ValidForStart  string `json:"validForStart"`
	ValidForEnd    string `json:"validForEnd"`
}

type PaymentMethodDTO struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	Token         string `json:"token"`
	Details       string `json:"details"` // JSON string
	IsDefault     bool   `json:"isDefault"`
	ValidForStart string `json:"validForStart"`
	ValidForEnd   string `json:"validForEnd"`
}

type MarketSegmentDTO struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

type UpdateCustomerPayload struct {
	ID              string                `json:"id"`
	Status          domain.CustomerStatus `json:"status"`
	Name            string                `json:"name"`
	PartyID         string                `json:"partyId"`
	PartyType       string                `json:"partyType"`
	EngagedParty    *EngagedPartyDTO      `json:"engagedParty"`
	ContactMediums  []ContactMediumDTO    `json:"contactMediums"`
	Characteristics []CharacteristicDTO   `json:"characteristics"`
	PrivacyConsents []PrivacyConsentDTO   `json:"privacyConsents"`
	Accounts        []CustomerAccountDTO  `json:"accounts"`
	CreditProfiles  []CreditProfileDTO    `json:"creditProfiles"`
	RelatedParties  []RelatedPartyDTO     `json:"relatedParties"`
	PaymentMethods  []PaymentMethodDTO    `json:"paymentMethods"`
	MarketSegments  []MarketSegmentDTO    `json:"marketSegments"`
}

type GetCustomerPayload struct {
	ID string `json:"id"`
}

type SearchCustomerPayload struct {
	ID      string `json:"id"`
	Search  string `json:"search"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	PartyID string `json:"partyId"`
}

type DeleteCustomerPayload struct {
	ID string `json:"id"`
}

type LogInteractionPayload struct {
	ID              string `json:"id"`
	CustomerID      string `json:"customerId"`
	InteractionDate string `json:"interactionDate"`
	Channel         string `json:"channel"`
	Type            string `json:"type"`
	Description     string `json:"description"`
	AgentID         string `json:"agentId"`
}

// Handlers

func (h *Handlers) HandleOnboardCustomer(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload OnboardCustomerPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	// An id-less create derives its id from the message's correlation id, so a redelivery or
	// retry of the same message maps to the same customer instead of inserting a duplicate.
	derivedID := payload.ID == ""
	if derivedID {
		payload.ID = rabbitmq.DeriveCreateID("customer.customer", d.CorrelationId)
	}

	partyID, partyType, err := resolveEngagedParty(payload.EngagedParty, payload.PartyID, payload.PartyType)
	if err != nil {
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
	}

	// Validate party exists and is not deleted; its type is authoritative.
	if h.partyChecker != nil && partyID != "" {
		actual, err := h.partyChecker.CheckParty(ctx, partyID)
		if err != nil {
			return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
		}
		if partyType, err = reconcilePartyType(partyType, actual, ""); err != nil {
			return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
		}
	}

	customer := &domain.Customer{
		ID:        payload.ID,
		Name:      payload.Name,
		Status:    domain.CustomerStatusActive,
		PartyID:   partyID,
		PartyType: partyType,
	}

	for _, acc := range payload.Accounts {
		customer.Accounts = append(customer.Accounts, domain.CustomerAccount{
			ID:            acc.ID,
			Name:          acc.Name,
			AccountStatus: acc.AccountStatus,
			AccountType:   acc.AccountType,
			BillFormat:    acc.BillFormat,
			BillingCycle:  acc.BillingCycle,
		})
	}

	for _, cp := range payload.CreditProfiles {
		customer.CreditProfiles = append(customer.CreditProfiles, domain.CreditProfile{
			ID:              cp.ID,
			CreditRiskScore: cp.CreditRiskScore,
			CreditScore:     cp.CreditScore,
		})
	}

	for _, cm := range payload.ContactMediums {
		customer.ContactMediums = append(customer.ContactMediums, domain.ContactMedium{
			ID:              cm.ID,
			MediumType:      cm.MediumType,
			Preferred:       cm.Preferred,
			Value:           cm.Value,
			Street1:         cm.Street1,
			Street2:         cm.Street2,
			City:            cm.City,
			StateOrProvince: cm.StateOrProvince,
			Postcode:        cm.Postcode,
			Country:         cm.Country,
		})
	}

	for _, ch := range payload.Characteristics {
		customer.Characteristics = append(customer.Characteristics, domain.CustomerCharacteristic{
			ID:        ch.ID,
			Name:      ch.Name,
			Value:     ch.Value,
			ValueType: ch.ValueType,
		})
	}

	for _, p := range payload.PrivacyConsents {
		customer.PrivacyConsents = append(customer.PrivacyConsents, h.mapPrivacyConsent(p, customer.ID))
	}

	for _, rp := range payload.RelatedParties {
		customer.RelatedParties = append(customer.RelatedParties, h.mapRelatedParty(rp, customer.ID))
	}

	for _, pm := range payload.PaymentMethods {
		customer.PaymentMethods = append(customer.PaymentMethods, h.mapPaymentMethod(pm, customer.ID))
	}

	for _, ms := range payload.MarketSegments {
		customer.MarketSegments = append(customer.MarketSegments, h.mapMarketSegment(ms, customer.ID))
	}

	// Transaction
	err = h.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		if err := h.repo.CreateCustomer(ctx, customer); err != nil {
			return fmt.Errorf("failed to create customer: %w", err)
		}

		// Publish event
		if err := h.eventPublisher.Publish(ctx, EvtCustomerCreated, customer); err != nil {
			return fmt.Errorf("failed to publish event: %w", err)
		}
		return nil
	})
	if err != nil {
		if derivedID && isDuplicateKey(err) {
			// The first delivery already committed this customer: reply with it, not a conflict.
			if existing, getErr := h.repo.GetCustomer(ctx, payload.ID); getErr == nil {
				return h.replyTo(ctx, d, existing)
			}
		}
		return err
	}

	// Reply with the stored row, the same shape a redelivery's reply has (Postgres truncates
	// timestamps to microseconds). The create committed, so a failed read-back falls back to the
	// entity that was built.
	stored, getErr := h.repo.GetCustomer(ctx, customer.ID)
	if getErr != nil {
		slog.Warn("create committed but read-back failed, replying with the built entity", "customer_id", customer.ID, "error", getErr)
	} else if stored != nil {
		return h.replyTo(ctx, d, stored)
	}
	return h.replyTo(ctx, d, customer)
}

func (h *Handlers) HandleUpdateCustomer(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload UpdateCustomerPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	updates := make(map[string]any)
	if payload.Status != "" {
		updates["status"] = payload.Status
	}
	if payload.Name != "" {
		updates["name"] = payload.Name
	}
	// Re-pointing the customer to another party: id and type change together (a party id never
	// changes type), so the type cannot be patched on its own.
	//
	// A rejected re-point is answered with the classified error envelope and acked, like create:
	// the caller (the self-service edit form) is waiting on the reply and a nack would dead-letter
	// the command and leave it to time out.
	reject := func(err error) error {
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
	}
	partyID, partyType, err := resolveEngagedParty(payload.EngagedParty, payload.PartyID, payload.PartyType)
	if err != nil {
		return reject(err)
	}
	if partyID == "" && partyType != "" {
		return reject(fmt.Errorf("the party type cannot change without a party id: %w", domain.ErrInvalidPayload))
	}
	if partyID != "" {
		partyType, err = h.repointedPartyType(ctx, payload.ID, partyID, partyType)
		if err != nil {
			return reject(err)
		}
		updates["party_id"] = partyID
		updates["party_type"] = partyType
	}

	if len(payload.PrivacyConsents) > 0 {
		var privacy []domain.PrivacyConsent
		for _, p := range payload.PrivacyConsents {
			privacy = append(privacy, h.mapPrivacyConsent(p, payload.ID))
		}
		updates["privacy_consents"] = privacy
	}
	if len(payload.Accounts) > 0 {
		var accounts []domain.CustomerAccount
		for _, a := range payload.Accounts {
			accounts = append(accounts, domain.CustomerAccount{
				ID:            a.ID,
				CustomerID:    payload.ID,
				Name:          a.Name,
				AccountStatus: a.AccountStatus,
				AccountType:   a.AccountType,
			})
		}
		updates["accounts"] = accounts
	}
	if len(payload.CreditProfiles) > 0 {
		var profiles []domain.CreditProfile
		for _, p := range payload.CreditProfiles {
			profiles = append(profiles, domain.CreditProfile{
				ID:              p.ID,
				CustomerID:      payload.ID,
				CreditRiskScore: p.CreditRiskScore,
				CreditScore:     p.CreditScore,
			})
		}
		updates["credit_profiles"] = profiles
	}
	if len(payload.RelatedParties) > 0 {
		var related []domain.RelatedParty
		for _, rp := range payload.RelatedParties {
			related = append(related, h.mapRelatedParty(rp, payload.ID))
		}
		updates["related_parties"] = related
	}
	if len(payload.PaymentMethods) > 0 {
		var payment []domain.PaymentMethod
		for _, pm := range payload.PaymentMethods {
			payment = append(payment, h.mapPaymentMethod(pm, payload.ID))
		}
		updates["payment_methods"] = payment
	}
	if len(payload.MarketSegments) > 0 {
		var segments []domain.MarketSegment
		for _, ms := range payload.MarketSegments {
			segments = append(segments, h.mapMarketSegment(ms, payload.ID))
		}
		updates["market_segments"] = segments
	}

	if len(updates) == 0 {
		return fmt.Errorf("no valid fields to update provided")
	}

	err = h.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		if err := h.repo.PatchCustomer(ctx, payload.ID, updates); err != nil {
			return fmt.Errorf("failed to update customer: %w", err)
		}

		// Fetch for event payload
		updatedCustomer, err := h.repo.GetCustomer(ctx, payload.ID)
		if err != nil {
			return fmt.Errorf("failed to fetch updated customer: %w", err)
		}

		if err := h.eventPublisher.Publish(ctx, EvtCustomerUpdated, updatedCustomer); err != nil {
			return fmt.Errorf("failed to publish event: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}

	return h.replyTo(ctx, d, map[string]string{"status": "updated"})
}

// repointedPartyType validates a re-point of customerID to partyID and returns the type to store:
// the party must be usable, and the type must agree with Party Management's and with the type
// already stored when the customer already points at that id.
func (h *Handlers) repointedPartyType(ctx context.Context, customerID, partyID, given string) (string, error) {
	existing, err := h.repo.GetCustomer(ctx, customerID)
	if err != nil {
		return "", fmt.Errorf("failed to get customer: %w", err)
	}
	stored := ""
	if existing.PartyID == partyID {
		stored = existing.PartyType
	}
	actual := ""
	if h.partyChecker != nil {
		if actual, err = h.partyChecker.CheckParty(ctx, partyID); err != nil {
			return "", err
		}
	}
	return reconcilePartyType(given, actual, stored)
}

func (h *Handlers) HandleGetCustomer(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload GetCustomerPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	customer, err := h.repo.GetCustomer(ctx, payload.ID)
	if err != nil {
		return fmt.Errorf("failed to get customer: %w", err)
	}

	return h.replyTo(ctx, d, customer)
}

func (h *Handlers) HandleSearchCustomer(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload SearchCustomerPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	criteria := make(map[string]any)
	if payload.ID != "" {
		criteria["id"] = payload.ID
	}
	if payload.Search != "" {
		criteria["search"] = payload.Search
	}
	if payload.Name != "" {
		criteria["name"] = payload.Name
	}
	if payload.Status != "" {
		criteria["status"] = payload.Status
	}
	if payload.PartyID != "" {
		criteria["party_id"] = payload.PartyID
	}

	customers, err := h.repo.SearchCustomers(ctx, criteria)
	if err != nil {
		return fmt.Errorf("failed to search customers: %w", err)
	}

	if d.ReplyTo != "" {
		return h.replyTo(ctx, d, customers)
	}

	return nil
}

func (h *Handlers) HandleDeleteCustomer(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload DeleteCustomerPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	// Authentication (the Authorization header, JWTMiddleware) and authorisation happened before this
	// handler; the erasure then follows PERSONAL_DATA.md 4.11: existence check, intent in the ledger,
	// journal entry, delete. A failure after the intent is retried by the erasure worker, and a repeated
	// command reuses the open request.
	requestID, err := h.eraser.Record(ctx, payload.ID, h.actor(ctx))
	if err != nil {
		return err
	}
	if err := h.eraser.Process(ctx, requestID); err != nil {
		return fmt.Errorf("failed to delete customer: %w", err)
	}

	return h.replyTo(ctx, d, map[string]string{"status": "deleted"})
}

func (h *Handlers) HandleLogInteraction(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload LogInteractionPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	derivedID := payload.ID == ""
	if derivedID {
		payload.ID = rabbitmq.DeriveCreateID("customer.interaction", d.CorrelationId)
	}

	var interactionDate time.Time
	if payload.InteractionDate != "" {
		interactionDate, _ = time.Parse(time.RFC3339, payload.InteractionDate)
	} else {
		interactionDate = time.Now().UTC()
	}

	interaction := &domain.CustomerInteraction{
		ID:              payload.ID,
		CustomerID:      payload.CustomerID,
		InteractionDate: interactionDate,
		Channel:         payload.Channel,
		Type:            payload.Type,
		Description:     payload.Description,
		AgentID:         payload.AgentID,
	}

	if err := h.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		return h.repo.AddInteraction(ctx, interaction)
	}); err != nil {
		// A duplicate derived id means the first delivery already logged it: reply as it did.
		if !derivedID || !isDuplicateKey(err) {
			return fmt.Errorf("failed to log interaction: %w", err)
		}
	}

	return h.replyTo(ctx, d, map[string]string{"status": "logged", "id": interaction.ID})
}

// Party Event Handlers

type PartyEventPayload struct {
	ID          string `json:"id"`
	Type        string `json:"@type"`
	GivenName   string `json:"givenName,omitempty"`
	FamilyName  string `json:"familyName,omitempty"`
	TradingName string `json:"tradingName,omitempty"`
}

func (h *Handlers) HandlePartyEvent(ctx context.Context, d amqp.Delivery) error {
	// For events, we might have a user or use system user
	ctx = h.extractUser(ctx, d)
	if ctx.Value(domain.UserContextKey) == nil {
		ctx = context.WithValue(ctx, domain.UserContextKey, audituser.SystemUser("customer-management"))
	}

	var payload PartyEventPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal party event: %w", err)
	}

	switch d.RoutingKey {
	case EvtPartyUpdated:
		return h.handlePartyUpdated(ctx, payload)
	case EvtPartyDeleted:
		return h.handlePartyDeleted(ctx, payload)
	case EvtPartyDeletionInitiated:
		return h.handlePartyDeletionInitiated(ctx, payload)
	}

	return nil
}

func (h *Handlers) handlePartyUpdated(ctx context.Context, p PartyEventPayload) error {
	// Find all customers linked to this party
	customers, err := h.repo.SearchCustomers(ctx, map[string]any{"party_id": p.ID})
	if err != nil {
		return err
	}

	for _, cust := range customers {
		newName := ""
		if p.Type == "Individual" {
			newName = fmt.Sprintf("%s %s", p.GivenName, p.FamilyName)
		} else {
			newName = p.TradingName
		}

		if cust.Name != newName {
			updates := map[string]any{"name": newName}
			if err := h.patchCustomer(ctx, cust.ID, updates); err != nil {
				slog.Error("failed to sync party update to customer", "customer_id", cust.ID, "error", err)
			}
		}
	}
	return nil
}

// handlePartyDeleted erases every customer of the deleted party through the same path as
// cmd.customer.delete (intent, journal entry, delete, evt.customer.deleted): a person's erasure is
// the deletion of the party and of its customers (PERSONAL_DATA.md 4.2). The intents are recorded
// first; a customer whose erase then fails is left to the erasure worker, which finishes it, so the
// event is not retried for it. Failing to find the customers or to record an intent fails the event.
func (h *Handlers) handlePartyDeleted(ctx context.Context, p PartyEventPayload) error {
	customers, err := h.repo.SearchCustomers(ctx, map[string]any{"party_id": p.ID})
	if err != nil {
		return err
	}

	actor := h.actor(ctx)
	requests := make([]string, 0, len(customers))
	for _, cust := range customers {
		id, err := h.eraser.Record(ctx, cust.ID, actor)
		if errors.Is(err, domain.ErrNotFound) {
			continue // erased meanwhile
		}
		if err != nil {
			return fmt.Errorf("failed to record the erasure of a customer of party %s: %w", p.ID, err)
		}
		requests = append(requests, id)
	}
	for _, id := range requests {
		if err := h.eraser.Process(ctx, id); err != nil {
			slog.Error("failed to erase a customer of a deleted party now, the erasure worker retries it", "party_id", p.ID, "request_id", id, "error", err)
		}
	}
	return nil
}

func (h *Handlers) handlePartyDeletionInitiated(ctx context.Context, p PartyEventPayload) error {
	if p.ID == "" {
		slog.Warn("received deletion initiated with empty ID")
		return nil
	}

	// Check for active customers
	customers, err := h.repo.SearchCustomers(ctx, map[string]any{"party_id": p.ID})
	if err != nil {
		return fmt.Errorf("failed to search customers: %w", err)
	}

	hasActive := false
	for _, c := range customers {
		if c.Status != domain.CustomerStatusClosed && c.Status != domain.CustomerStatusSuspended {
			hasActive = true
			break
		}
	}

	partyCommandExchange := "tmf.party"
	cmdPayload := map[string]string{"id": p.ID}

	if hasActive {
		slog.Info("blocking party deletion: active customers found", "party_id", p.ID)
		if err := h.publisher.Publish(ctx, partyCommandExchange, CmdPartyCancelDeletion, cmdPayload); err != nil {
			return fmt.Errorf("failed to publish cancel command: %w", err)
		}
	} else {
		slog.Info("approving party deletion: no active customers", "party_id", p.ID)
		if err := h.publisher.Publish(ctx, partyCommandExchange, CmdPartyFinalizeDeletion, cmdPayload); err != nil {
			return fmt.Errorf("failed to publish finalize command: %w", err)
		}
	}

	return nil
}

// Helpers

// patchCustomer patches one customer in its own transaction, so the audit user of the context is
// set on it. A party event syncs each linked customer independently: one failing patch is logged
// by the caller and does not roll back the others.
func (h *Handlers) patchCustomer(ctx context.Context, id string, updates map[string]any) error {
	return h.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		return h.repo.PatchCustomer(ctx, id, updates)
	})
}

// actor is the identity recorded as the requester of an erasure: the acting user, else the service.
func (h *Handlers) actor(ctx context.Context) string {
	if user, ok := ctx.Value(domain.UserContextKey).(string); ok && user != "" {
		return user
	}
	return audituser.SystemUser("customer-management")
}

func (h *Handlers) extractUser(ctx context.Context, d amqp.Delivery) context.Context {
	if user, ok := d.Headers["user"].(string); ok && user != "" {
		ctx = context.WithValue(ctx, domain.UserContextKey, user)
	}
	if auth, ok := d.Headers["Authorization"].(string); ok && auth != "" {
		ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), auth)
	}
	return ctx
}

func (h *Handlers) replyTo(ctx context.Context, d amqp.Delivery, payload any) error {
	if d.ReplyTo == "" {
		return nil
	}

	if d.CorrelationId != "" {
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, d.CorrelationId)
	}

	return h.publisher.Publish(ctx, "", d.ReplyTo, payload)
}

func (h *Handlers) mapPrivacyConsent(dto PrivacyConsentDTO, customerID string) domain.PrivacyConsent {
	var start time.Time
	if dto.ValidForStart != "" {
		start, _ = time.Parse(time.RFC3339, dto.ValidForStart)
	}

	return domain.PrivacyConsent{
		ID:            dto.ID,
		CustomerID:    customerID,
		ConsentType:   dto.ConsentType,
		Status:        dto.Status,
		ValidForStart: start,
	}
}

func (h *Handlers) mapRelatedParty(dto RelatedPartyDTO, customerID string) domain.RelatedParty {
	var start, end time.Time
	if dto.ValidForStart != "" {
		start, _ = time.Parse(time.RFC3339, dto.ValidForStart)
	}
	if dto.ValidForEnd != "" {
		parsedEnd, _ := time.Parse(time.RFC3339, dto.ValidForEnd)
		end = parsedEnd
	}

	res := domain.RelatedParty{
		ID:             dto.ID,
		CustomerID:     customerID,
		RelatedPartyID: dto.RelatedPartyID,
		Role:           dto.Role,
		Name:           dto.Name,
		ValidForStart:  start,
	}
	if !end.IsZero() {
		res.ValidForEnd = &end
	}
	return res
}

func (h *Handlers) mapPaymentMethod(dto PaymentMethodDTO, customerID string) domain.PaymentMethod {
	var start, end time.Time
	if dto.ValidForStart != "" {
		start, _ = time.Parse(time.RFC3339, dto.ValidForStart)
	}
	if dto.ValidForEnd != "" {
		parsedEnd, _ := time.Parse(time.RFC3339, dto.ValidForEnd)
		end = parsedEnd
	}

	res := domain.PaymentMethod{
		ID:            dto.ID,
		CustomerID:    customerID,
		Type:          dto.Type,
		Token:         dto.Token,
		Details:       json.RawMessage(dto.Details),
		IsDefault:     dto.IsDefault,
		ValidForStart: start,
	}
	if !end.IsZero() {
		res.ValidForEnd = &end
	}
	return res
}

func (h *Handlers) mapMarketSegment(dto MarketSegmentDTO, customerID string) domain.MarketSegment {
	return domain.MarketSegment{
		ID:         dto.ID,
		CustomerID: customerID,
		Name:       dto.Name,
		Category:   dto.Category,
	}
}
