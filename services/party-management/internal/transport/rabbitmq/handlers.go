package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/domain"
	"tmf/services/party-management/internal/partyid"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	EventExchange      = "tmf.events"
	DeadLetterExchange = "tmf.dlx"
	DeadLetterQueue    = "party.dlq"
	PartyQueue         = "party.commands"
	CommandExchange    = "tmf.party"

	// Commands
	CmdPartyCreate = "cmd.party.create"
	CmdPartyUpdate = "cmd.party.update"
	CmdPartyPatch  = "cmd.party.patch"
	CmdPartyDelete = "cmd.party.delete"

	// Queries
	QueryPartyGet    = "query.party.get"
	QueryPartySearch = "query.party.search"

	// Events
	EvtPartyCreated           = "evt.party.created"
	EvtPartyUpdated           = "evt.party.updated"
	EvtPartyDeleted           = "evt.party.deleted"
	EvtPartyStateChange       = "evt.party.stateChange"
	EvtPartyDeletionInitiated = "evt.party.deletion_initiated"

	// External Events
	EvtCustomerCreated = "evt.customer.created"

	// Saga Commands
	CmdPartyFinalizeDeletion = "cmd.party.finalize_deletion"
	CmdPartyCancelDeletion   = "cmd.party.cancel_deletion"
	CmdPartyPurge            = "cmd.party.purge"
	// CmdPartyInitiateDeletion is sent by customer-management, through its outbox and the
	// customer.events exchange, when the customer it erased was the last of the person (owner decision
	// 2026-12-31). It starts the same saga as cmd.party.delete, without a user token.
	CmdPartyInitiateDeletion = "cmd.party.initiate_deletion"
)

// CustomerChecker is a port for checking whether a party has linked customers.
// Implemented by an adapter in main.go using the shared RPC client.
type CustomerChecker interface {
	HasCustomers(ctx context.Context, partyID string) (bool, error)
}

// Handlers manages command and query handling
type Handlers struct {
	repo            domain.Repository
	eventPublisher  domain.EventPublisher
	rpcPublisher    rabbitmq.Publisher
	tm              domain.TransactionManager
	customerChecker CustomerChecker
}

func NewHandlers(repo domain.Repository, eventPublisher domain.EventPublisher, rpcPublisher rabbitmq.Publisher, tm domain.TransactionManager) *Handlers {
	return &Handlers{
		repo:           repo,
		eventPublisher: eventPublisher,
		rpcPublisher:   rpcPublisher,
		tm:             tm,
	}
}

// WithCustomerChecker injects the optional customer checker dependency.
func (h *Handlers) WithCustomerChecker(c CustomerChecker) *Handlers {
	h.customerChecker = c
	return h
}

// --- Command Payloads ---

type CreateIndividualPayload struct {
	ID                 string                 `json:"id"`
	GivenName          string                 `json:"givenName"`
	FamilyName         string                 `json:"familyName"`
	MiddleName         string                 `json:"middleName,omitempty"`
	BirthDate          string                 `json:"birthDate,omitempty"`
	Gender             string                 `json:"gender,omitempty"`
	Href               string                 `json:"href"`
	ContactMediums     []ContactMediumDTO     `json:"contactMediums,omitempty"`
	Identifications    []IdentificationDTO    `json:"identifications,omitempty"`
	RelatedParties     []RelatedPartyDTO      `json:"relatedParties,omitempty"`
	Characteristics    []CharacteristicDTO    `json:"characteristics,omitempty"`
	ExternalReferences []ExternalReferenceDTO `json:"externalReferences,omitempty"`
	TaxExemptions      []TaxExemptionDTO      `json:"taxExemptions,omitempty"`
	Attachments        []AttachmentDTO        `json:"attachments,omitempty"`
}

func (p *CreateIndividualPayload) Validate() error {
	if p.ID == "" {
		return domain.ErrIDRequired
	}
	return nil
}

type CreateOrganizationPayload struct {
	ID                 string                 `json:"id"`
	TradingName        string                 `json:"tradingName"`
	IsLegalEntity      bool                   `json:"isLegalEntity"`
	OrganizationType   string                 `json:"organizationType,omitempty"`
	Href               string                 `json:"href"`
	ContactMediums     []ContactMediumDTO     `json:"contactMediums,omitempty"`
	Identifications    []IdentificationDTO    `json:"identifications,omitempty"`
	RelatedParties     []RelatedPartyDTO      `json:"relatedParties,omitempty"`
	Characteristics    []CharacteristicDTO    `json:"characteristics,omitempty"`
	ExternalReferences []ExternalReferenceDTO `json:"externalReferences,omitempty"`
	TaxExemptions      []TaxExemptionDTO      `json:"taxExemptions,omitempty"`
	Attachments        []AttachmentDTO        `json:"attachments,omitempty"`
}

func (p *CreateOrganizationPayload) Validate() error {
	if p.ID == "" {
		return domain.ErrIDRequired
	}
	return nil
}

type CreatePartyPayload struct {
	Type         string                     `json:"@type"` // "Individual" or "Organization"
	Individual   *CreateIndividualPayload   `json:"individual,omitempty"`
	Organization *CreateOrganizationPayload `json:"organization,omitempty"`
}

func (p *CreatePartyPayload) Validate() error {
	switch p.Type {
	case "Individual":
		if p.Individual == nil {
			return fmt.Errorf("%w: missing individual payload", domain.ErrInvalidPayload)
		}
		return p.Individual.Validate()
	case "Organization":
		if p.Organization == nil {
			return fmt.Errorf("%w: missing organization payload", domain.ErrInvalidPayload)
		}
		return p.Organization.Validate()
	default:
		return domain.ErrInvalidType
	}
}

type UpdatePartyPayload struct {
	ID           string                     `json:"id"`
	Type         string                     `json:"@type"`
	Status       string                     `json:"status,omitempty"`
	Individual   *CreateIndividualPayload   `json:"individual,omitempty"`
	Organization *CreateOrganizationPayload `json:"organization,omitempty"`
}

func (p *UpdatePartyPayload) Validate() error {
	if p.ID == "" {
		return domain.ErrIDRequired
	}
	switch p.Type {
	case "Individual":
		if p.Individual == nil {
			return fmt.Errorf("%w: missing individual payload", domain.ErrInvalidPayload)
		}
		return p.Individual.Validate()
	case "Organization":
		if p.Organization == nil {
			return fmt.Errorf("%w: missing organization payload", domain.ErrInvalidPayload)
		}
		return p.Organization.Validate()
	default:
		return domain.ErrInvalidType
	}
}

type PatchPartyPayload struct {
	ID         string  `json:"id"`
	GivenName  *string `json:"givenName,omitempty"`
	FamilyName *string `json:"familyName,omitempty"`
	Status     *string `json:"status,omitempty"`
}

func (p *PatchPartyPayload) Validate() error {
	if p.ID == "" {
		return domain.ErrIDRequired
	}
	return nil
}

type DeletePartyPayload struct {
	ID string `json:"id"`
}

type GetPartyPayload struct {
	ID string `json:"id"`
}

type SearchPartyPayload struct {
	Search            *string `json:"search,omitempty"`
	Name              *string `json:"name,omitempty"`
	GivenName         *string `json:"givenName,omitempty"`
	FamilyName        *string `json:"familyName,omitempty"`
	TradingName       *string `json:"tradingName,omitempty"`
	Type              *string `json:"type,omitempty"`
	ExternalReference *string `json:"externalReference,omitempty"`
	Email             *string `json:"email,omitempty"`
	Status            *string `json:"status,omitempty"`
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

type IdentificationDTO struct {
	ID                 string `json:"id"`
	IdentificationType string `json:"identificationType"`
	IdentificationID   string `json:"identificationId"`
	IssuingAuthority   string `json:"issuingAuthority"`
	IssuingDate        string `json:"issuingDate"` // string for parsing
}

type RelatedPartyDTO struct {
	ID               string   `json:"id"`
	RelatedPartyID   string   `json:"relatedPartyId"`
	RelatedPartyName string   `json:"relatedPartyName"`
	Role             string   `json:"role"`
	Permissions      []string `json:"permissions"`
}

type CharacteristicDTO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Value     string `json:"value"`
	ValueType string `json:"valueType"`
}

type ExternalReferenceDTO struct {
	ID                  string `json:"id"`
	ExternalSystemID    string `json:"externalSystemId"`
	ExternalReferenceID string `json:"externalReferenceId"`
}

type TaxExemptionDTO struct {
	ID                  string `json:"id"`
	CertificateNumber   string `json:"certificateNumber"`
	IssuingJurisdiction string `json:"issuingJurisdiction"`
	ValidForStart       string `json:"validForStart"`
	ValidForEnd         string `json:"validForEnd"`
}

type AttachmentDTO struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	MimeType       string `json:"mimeType"`
	AttachmentType string `json:"attachmentType"`
	RefType        string `json:"refType"`
	RefID          string `json:"refId"`
	URL            string `json:"url,omitempty"`
	Content        []byte `json:"content,omitempty"` // For upload
}

// --- Handlers ---

func (h *Handlers) HandleCreateParty(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)

	// Determine type from flat JSON
	var typeInfo struct {
		Type string `json:"@type"`
	}
	if err := json.Unmarshal(d.Body, &typeInfo); err != nil {
		return fmt.Errorf("failed to unmarshal type info: %w", err)
	}

	now := time.Now().UTC()

	switch typeInfo.Type {
	case "Individual":
		var payload CreateIndividualPayload
		if err := json.Unmarshal(d.Body, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal Individual payload: %w", err)
		}
		payload.ID = partyid.Canonical(payload.ID)

		// An id-less create derives its id from the message's correlation id, so a redelivery
		// or retry of the same message maps to the same party instead of inserting a duplicate.
		derivedID := payload.ID == ""
		if derivedID {
			payload.ID = rabbitmq.DeriveCreateID("party.individual", d.CorrelationId)
		}

		ind := &domain.Individual{
			Party: domain.Party{
				ID:        payload.ID,
				Type:      domain.PartyTypeIndividual,
				Href:      payload.Href,
				Status:    "Initialized",
				CreatedAt: now,
				UpdatedAt: now,
			},
			GivenName:  payload.GivenName,
			FamilyName: payload.FamilyName,
			MiddleName: payload.MiddleName,
			BirthDate:  payload.BirthDate,
			Gender:     payload.Gender,
		}

		ind.ContactMediums = h.mapContactMediums(payload.ContactMediums, ind.ID)
		ind.Identifications = h.mapIdentifications(payload.Identifications, ind.ID)
		ind.RelatedParties = h.mapRelatedParties(payload.RelatedParties, ind.ID)
		ind.Characteristics = h.mapCharacteristics(payload.Characteristics, ind.ID)
		ind.ExternalReferences = h.mapExternalReferences(payload.ExternalReferences, ind.ID)
		ind.TaxExemptions = h.mapTaxExemptions(payload.TaxExemptions, ind.ID)
		if err := validateAttachments(payload.Attachments, nil); err != nil {
			return err
		}
		ind.Attachments = h.mapAttachments(payload.Attachments, ind.ID)

		if err := h.tm.Run(ctx, func(txCtx context.Context) error {
			if err := h.repo.CreateIndividual(txCtx, ind); err != nil {
				return fmt.Errorf("failed to create individual: %w", err)
			}

			if err := h.publishEvent(txCtx, EvtPartyCreated, ind); err != nil {
				return err
			}
			return nil
		}); err != nil {
			if derivedID && isDuplicateKey(err) {
				// The first delivery already committed this party: reply with it, not a conflict.
				if existing, getErr := h.repo.GetIndividual(ctx, ind.ID); getErr == nil {
					return h.replyTo(ctx, d, existing)
				}
			}
			return err
		}

		slog.Info("created individual", "party_id", ind.ID)
		// Reply with the stored row, the same shape a redelivery's reply has (Postgres truncates
		// timestamps to microseconds and the repository fills in child timestamps). The create
		// committed, so a failed read-back falls back to the entity that was built.
		stored, getErr := h.repo.GetIndividual(ctx, ind.ID)
		if getErr != nil {
			slog.Warn("create committed but read-back failed, replying with the built entity", "party_id", ind.ID, "error", getErr)
		} else if stored != nil {
			return h.replyTo(ctx, d, stored)
		}
		return h.replyTo(ctx, d, ind)

	case "Organization":
		var payload CreateOrganizationPayload
		if err := json.Unmarshal(d.Body, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal Organization payload: %w", err)
		}
		payload.ID = partyid.Canonical(payload.ID)

		// An id-less create derives its id from the message's correlation id, so a redelivery
		// or retry of the same message maps to the same party instead of inserting a duplicate.
		derivedID := payload.ID == ""
		if derivedID {
			payload.ID = rabbitmq.DeriveCreateID("party.organization", d.CorrelationId)
		}

		org := &domain.Organization{
			Party: domain.Party{
				ID:        payload.ID,
				Type:      domain.PartyTypeOrganization,
				Href:      payload.Href,
				Status:    "Initialized",
				CreatedAt: now,
				UpdatedAt: now,
			},
			TradingName:      payload.TradingName,
			IsLegalEntity:    payload.IsLegalEntity,
			OrganizationType: payload.OrganizationType,
		}

		org.ContactMediums = h.mapContactMediums(payload.ContactMediums, org.ID)
		org.Identifications = h.mapIdentifications(payload.Identifications, org.ID)
		org.RelatedParties = h.mapRelatedParties(payload.RelatedParties, org.ID)
		org.Characteristics = h.mapCharacteristics(payload.Characteristics, org.ID)
		org.ExternalReferences = h.mapExternalReferences(payload.ExternalReferences, org.ID)
		org.TaxExemptions = h.mapTaxExemptions(payload.TaxExemptions, org.ID)
		if err := validateAttachments(payload.Attachments, nil); err != nil {
			return err
		}
		org.Attachments = h.mapAttachments(payload.Attachments, org.ID)

		if err := h.tm.Run(ctx, func(txCtx context.Context) error {
			if err := h.repo.CreateOrganization(txCtx, org); err != nil {
				return fmt.Errorf("failed to create organization: %w", err)
			}

			if err := h.publishEvent(txCtx, EvtPartyCreated, org); err != nil {
				return err
			}
			return nil
		}); err != nil {
			if derivedID && isDuplicateKey(err) {
				// The first delivery already committed this party: reply with it, not a conflict.
				if existing, getErr := h.repo.GetOrganization(ctx, org.ID); getErr == nil {
					return h.replyTo(ctx, d, existing)
				}
			}
			return err
		}

		slog.Info("created organization", "party_id", org.ID)
		// Reply with the stored row (see the Individual case).
		stored, getErr := h.repo.GetOrganization(ctx, org.ID)
		if getErr != nil {
			slog.Warn("create committed but read-back failed, replying with the built entity", "party_id", org.ID, "error", getErr)
		} else if stored != nil {
			return h.replyTo(ctx, d, stored)
		}
		return h.replyTo(ctx, d, org)

	default:
		return domain.ErrInvalidType
	}
}

func (h *Handlers) HandleUpdateParty(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)

	var typeInfo struct {
		Type string `json:"@type"`
	}
	if err := json.Unmarshal(d.Body, &typeInfo); err != nil {
		return fmt.Errorf("failed to unmarshal type info: %w", err)
	}

	now := time.Now().UTC()

	switch typeInfo.Type {
	case "Individual":
		var payload CreateIndividualPayload // Use Same payload structure for update fields
		if err := json.Unmarshal(d.Body, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal Update payload: %w", err)
		}
		payload.ID = partyid.Canonical(payload.ID)

		// Status is handled separately as it's not in CreateIndividualPayload
		var statusPayload struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(d.Body, &statusPayload); err != nil {
			// Optional, but if malformed JSON we might warn
			slog.Warn("failed to unmarshal status from update body", "error", err)
		}

		if payload.ID == "" {
			return domain.ErrIDRequired
		}

		existingParty, err := h.repo.GetParty(ctx, payload.ID)
		if err != nil {
			return fmt.Errorf("failed to get existing party: %w", err)
		}
		oldStatus := existingParty.Status
		newStatus, err := domain.CheckStatusTransition(domain.PartyTypeIndividual, oldStatus, statusPayload.Status)
		if err != nil {
			return err
		}

		ind := &domain.Individual{
			Party: domain.Party{
				ID:        payload.ID,
				Type:      domain.PartyTypeIndividual,
				Href:      payload.Href,
				Status:    newStatus,
				CreatedAt: existingParty.CreatedAt, // Preserve creation time
				UpdatedAt: now,
			},
			GivenName:  payload.GivenName,
			FamilyName: payload.FamilyName,
			MiddleName: payload.MiddleName,
			BirthDate:  payload.BirthDate,
			Gender:     payload.Gender,
		}

		ind.ContactMediums = h.mapContactMediums(payload.ContactMediums, ind.ID)
		ind.Identifications = h.mapIdentifications(payload.Identifications, ind.ID)
		ind.RelatedParties = h.mapRelatedParties(payload.RelatedParties, ind.ID)
		ind.Characteristics = h.mapCharacteristics(payload.Characteristics, ind.ID)
		ind.ExternalReferences = h.mapExternalReferences(payload.ExternalReferences, ind.ID)
		ind.TaxExemptions = h.mapTaxExemptions(payload.TaxExemptions, ind.ID)
		if err := validateAttachments(payload.Attachments, existingParty.Attachments); err != nil {
			return err
		}
		ind.Attachments = h.mapAttachments(payload.Attachments, ind.ID)

		if err := h.tm.Run(ctx, func(txCtx context.Context) error {
			if err := h.repo.UpdateIndividual(txCtx, ind); err != nil {
				return fmt.Errorf("failed to update individual: %w", err)
			}

			if err := h.publishEvent(txCtx, EvtPartyUpdated, ind); err != nil {
				return err
			}
			if oldStatus != newStatus {
				if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
					"id":       ind.ID,
					"oldState": oldStatus,
					"newState": newStatus,
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}

		slog.Info("updated individual", "party_id", ind.ID)

		return h.replyTo(ctx, d, ind)

	case "Organization":
		var payload CreateOrganizationPayload
		if err := json.Unmarshal(d.Body, &payload); err != nil {
			return fmt.Errorf("failed to unmarshal Organization update payload: %w", err)
		}
		payload.ID = partyid.Canonical(payload.ID)

		var statusPayload struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(d.Body, &statusPayload); err != nil {
			slog.Warn("failed to unmarshal status from update body", "error", err)
		}

		if payload.ID == "" {
			return domain.ErrIDRequired
		}

		existingParty, err := h.repo.GetParty(ctx, payload.ID)
		if err != nil {
			return fmt.Errorf("failed to get existing party: %w", err)
		}
		oldStatus := existingParty.Status
		newStatus, err := domain.CheckStatusTransition(domain.PartyTypeOrganization, oldStatus, statusPayload.Status)
		if err != nil {
			return err
		}

		org := &domain.Organization{
			Party: domain.Party{
				ID:        payload.ID,
				Type:      domain.PartyTypeOrganization,
				Href:      payload.Href,
				Status:    newStatus,
				CreatedAt: existingParty.CreatedAt,
				UpdatedAt: now,
			},
			TradingName:      payload.TradingName,
			IsLegalEntity:    payload.IsLegalEntity,
			OrganizationType: payload.OrganizationType,
		}

		org.ContactMediums = h.mapContactMediums(payload.ContactMediums, org.ID)
		org.Identifications = h.mapIdentifications(payload.Identifications, org.ID)
		org.RelatedParties = h.mapRelatedParties(payload.RelatedParties, org.ID)
		org.Characteristics = h.mapCharacteristics(payload.Characteristics, org.ID)
		org.ExternalReferences = h.mapExternalReferences(payload.ExternalReferences, org.ID)
		org.TaxExemptions = h.mapTaxExemptions(payload.TaxExemptions, org.ID)
		if err := validateAttachments(payload.Attachments, existingParty.Attachments); err != nil {
			return err
		}
		org.Attachments = h.mapAttachments(payload.Attachments, org.ID)

		if err := h.tm.Run(ctx, func(txCtx context.Context) error {
			if err := h.repo.UpdateOrganization(txCtx, org); err != nil {
				return fmt.Errorf("failed to update organization: %w", err)
			}

			if err := h.publishEvent(txCtx, EvtPartyUpdated, org); err != nil {
				return err
			}
			if oldStatus != newStatus {
				if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
					"id":       org.ID,
					"oldState": oldStatus,
					"newState": newStatus,
				}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}

		slog.Info("updated organization", "party_id", org.ID)

		return h.replyTo(ctx, d, org)

	default:
		return domain.ErrInvalidType
	}
}

func (h *Handlers) HandlePatchParty(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload PatchPartyPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal PatchPartyPayload: %w", err)
	}
	payload.ID = partyid.Canonical(payload.ID)

	if err := payload.Validate(); err != nil {
		return err
	}

	// Figure out type from database
	party, err := h.repo.GetParty(ctx, payload.ID)
	if err != nil {
		return fmt.Errorf("failed to get party for patch: %w", err)
	}

	switch party.Type {
	case domain.PartyTypeIndividual:
		var updatedInd *domain.Individual
		if err := h.tm.Run(ctx, func(txCtx context.Context) error {
			existing, err := h.repo.GetIndividual(txCtx, payload.ID)
			if err != nil {
				return err
			}
			oldStatus := existing.Status
			newStatus := oldStatus
			if payload.Status != nil {
				if newStatus, err = domain.CheckStatusTransition(domain.PartyTypeIndividual, oldStatus, *payload.Status); err != nil {
					return err
				}
			}
			if payload.GivenName != nil {
				existing.GivenName = *payload.GivenName
			}
			if payload.FamilyName != nil {
				existing.FamilyName = *payload.FamilyName
			}
			existing.Status = newStatus
			existing.UpdatedAt = time.Now().UTC()

			if err := h.repo.UpdateIndividual(txCtx, existing); err != nil {
				return fmt.Errorf("failed to patch individual: %w", err)
			}

			if err := h.publishEvent(txCtx, EvtPartyUpdated, existing); err != nil {
				return err
			}
			if oldStatus != newStatus {
				if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
					"id":       existing.ID,
					"oldState": oldStatus,
					"newState": newStatus,
				}); err != nil {
					return err
				}
			}
			updatedInd = existing
			return nil
		}); err != nil {
			return err
		}

		slog.Info("patched individual", "party_id", updatedInd.ID)
		return h.replyTo(ctx, d, updatedInd)

	case domain.PartyTypeOrganization:
		var updatedOrg *domain.Organization
		if err := h.tm.Run(ctx, func(txCtx context.Context) error {
			existingOrg, err := h.repo.GetOrganization(txCtx, payload.ID)
			if err != nil {
				return err
			}
			oldStatus := existingOrg.Status
			newStatus := oldStatus
			if payload.Status != nil {
				if newStatus, err = domain.CheckStatusTransition(domain.PartyTypeOrganization, oldStatus, *payload.Status); err != nil {
					return err
				}
				existingOrg.Status = newStatus
			}
			existingOrg.UpdatedAt = time.Now().UTC()

			if err := h.repo.UpdateOrganization(txCtx, existingOrg); err != nil {
				return fmt.Errorf("failed to patch organization: %w", err)
			}

			if err := h.publishEvent(txCtx, EvtPartyUpdated, existingOrg); err != nil {
				return err
			}
			if oldStatus != newStatus {
				if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
					"id":       existingOrg.ID,
					"oldState": oldStatus,
					"newState": newStatus,
				}); err != nil {
					return err
				}
			}
			updatedOrg = existingOrg
			return nil
		}); err != nil {
			return err
		}

		slog.Info("patched organization", "party_id", updatedOrg.ID)
		return h.replyTo(ctx, d, updatedOrg)
	}

	return fmt.Errorf("%w: %s", domain.ErrInvalidType, payload.ID)
}

// HandleDeleteParty is cmd.party.delete: a user (staff, through the BFF) starts the party deletion.
// The pre-check refuses it while the party has an active customer.
func (h *Handlers) HandleDeleteParty(ctx context.Context, d amqp.Delivery) error {
	return h.initiateDeletion(ctx, d, true)
}

// HandleInitiateDeletion is cmd.party.initiate_deletion: customer-management erased the last customer
// of the person and asks for the deletion of the person. It carries no token, so the pre-check RPC
// (which forwards the caller's token) cannot run; the saga's own check does the job: customer-management
// answers evt.party.deletion_initiated with cmd.party.cancel_deletion when any active customer exists.
// A party that is already gone is a success (nothing left to start), and a party already pending too.
func (h *Handlers) HandleInitiateDeletion(ctx context.Context, d amqp.Delivery) error {
	// The command carries no user (the data subject's id is kept out of the sender's outbox): the
	// audit rows of the saga start name the service that sent it.
	if user, _ := d.Headers["user"].(string); user == "" {
		ctx = context.WithValue(ctx, domain.UserContextKey, audituser.SystemUser("customer-management"))
	}
	return h.initiateDeletion(ctx, d, false)
}

func (h *Handlers) initiateDeletion(ctx context.Context, d amqp.Delivery, precheck bool) error {
	ctx = h.extractUser(ctx, d)
	var payload DeletePartyPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal DeletePartyPayload: %w", err)
	}
	payload.ID = partyid.Canonical(payload.ID)

	if payload.ID == "" {
		return domain.ErrIDRequired
	}

	// Pre-check: reject immediately if the party has linked customers. It fails closed: when the
	// check cannot be completed the delete is refused with an INTERNAL error reply, because
	// proceeding would let a party with customers into the saga unchecked.
	if precheck && h.customerChecker != nil {
		hasCustomers, err := h.customerChecker.HasCustomers(ctx, payload.ID)
		if err != nil {
			return fmt.Errorf("%w for party %s: %w", errCustomerCheckFailed, payload.ID, err)
		}
		if hasCustomers {
			return h.replyTo(ctx, d, map[string]string{"error": "party has linked customers and cannot be deleted", "code": CodeConflict})
		}
	}

	// 1. Get current party
	if err := h.tm.Run(ctx, func(txCtx context.Context) error {
		party, err := h.repo.GetParty(txCtx, payload.ID)
		if errors.Is(err, domain.ErrNotFound) && !precheck {
			slog.Info("party deletion not started: the party is already gone", "party_id", payload.ID)
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to get party: %w", err)
		}

		// 2. Initiate Deletion (Saga Start)
		oldStatus := party.Status
		newStatus := string(domain.PartyStatusDeletionPending)

		if !precheck && oldStatus == string(domain.PartyStatusDeleted) {
			// An internal start (cmd.party.initiate_deletion) never revives an erased person.
			slog.Info("party deletion not started: the party is already deleted", "party_id", payload.ID)
			return nil
		}

		if oldStatus == newStatus {
			slog.Info("party deletion already pending", "party_id", payload.ID)
			return nil // Already pending, just return success
		}

		if party.Type == domain.PartyTypeIndividual {
			ind, err := h.repo.GetIndividual(txCtx, payload.ID)
			if err != nil {
				return err
			}
			ind.Status = newStatus
			if err := h.repo.UpdateIndividual(txCtx, ind); err != nil {
				return fmt.Errorf("failed to update status to pending: %w", err)
			}
		} else {
			org, err := h.repo.GetOrganization(txCtx, payload.ID)
			if err != nil {
				return err
			}
			org.Status = newStatus
			if err := h.repo.UpdateOrganization(txCtx, org); err != nil {
				return fmt.Errorf("failed to update status to pending: %w", err)
			}
		}

		// 3. Publish Deletion Initiated Event
		if err := h.publishEvent(txCtx, EvtPartyDeletionInitiated, map[string]any{
			"id":   payload.ID,
			"type": party.Type,
		}); err != nil {
			return err
		}

		// Also publish state change
		if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
			"id":       payload.ID,
			"oldState": oldStatus,
			"newState": newStatus,
		}); err != nil {
			return err
		}

		slog.Info("party deletion initiated", "party_id", payload.ID)
		return nil
	}); err != nil {
		return err
	}

	return h.replyTo(ctx, d, map[string]string{"status": "deletion_initiated"})
}

// loadIndividual reads the individual of a party whose base row exists. A missing individual row
// is an inconsistency redelivery cannot fix, so the error is marked rabbitmq.Permanent; any other
// error is a database failure returned unmarked, hence transient. The listener honours the mark:
// a command or event whose handler fails permanently is dead-lettered on the first attempt, while a
// transient failure is retried under the shared pkg/rabbitmq policy (3 retries, 500ms doubling) and
// dead-lettered if it outlasts it. An RPC request (ReplyTo set) is never retried: it is answered
// at once with the error envelope (INTERNAL for either kind here, since the marker is not a code).
func (h *Handlers) loadIndividual(ctx context.Context, id string) (*domain.Individual, error) {
	ind, err := h.repo.GetIndividual(ctx, id)
	if err != nil {
		err = fmt.Errorf("failed to load individual %s: %w", id, err)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, rabbitmq.Permanent(err)
		}
		return nil, err
	}
	return ind, nil
}

// loadOrganization is loadIndividual for organizations.
func (h *Handlers) loadOrganization(ctx context.Context, id string) (*domain.Organization, error) {
	org, err := h.repo.GetOrganization(ctx, id)
	if err != nil {
		err = fmt.Errorf("failed to load organization %s: %w", id, err)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, rabbitmq.Permanent(err)
		}
		return nil, err
	}
	return org, nil
}

// HandleFinalizeDeletion is saga step 2. It no longer soft-deletes: the party is the person, so the
// finalisation hard-erases it (docs/architecture/PERSONAL_DATA.md 3.2, 4.2) in the same transaction
// that writes evt.party.deleted: every row and the attachment bytes, the audit copies, the outbox rows
// that name it, the tombstone and the confirmation. A redelivery after the erase (the party is gone but
// the ledger knows it) confirms again and succeeds; a party that never existed is still the not-found
// error and leaves no tombstone. A party in Deleted (soft-deleted by an earlier release) is erased too,
// without a second evt.party.deleted.
func (h *Handlers) HandleFinalizeDeletion(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload DeletePartyPayload // Reusing payload structure as it has ID
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}
	payload.ID = partyid.Canonical(payload.ID)

	return h.tm.Run(ctx, func(txCtx context.Context) error {
		party, err := h.repo.GetParty(txCtx, payload.ID)
		if errors.Is(err, domain.ErrNotFound) {
			// Gone: a rerun is confirmed again, anything else keeps the error of the lookup.
			if _, eraseErr := h.repo.ErasePerson(txCtx, payload.ID, domain.PartyStatusDeletionPending, domain.PartyStatusDeleted); !errors.Is(eraseErr, domain.ErrNotFound) {
				return eraseErr
			}
		}
		if err != nil {
			return err
		}

		status := domain.PartyStatus(party.Status)
		if status != domain.PartyStatusDeletionPending && status != domain.PartyStatusDeleted {
			slog.Warn("skipping finalize deletion: party not in pending state", "id", payload.ID, "status", party.Status)
			return nil
		}

		if _, err := h.repo.ErasePerson(txCtx, payload.ID, domain.PartyStatusDeletionPending, domain.PartyStatusDeleted); errors.Is(err, domain.ErrNotErasable) {
			slog.Warn("skipping finalize deletion: party changed state", "id", payload.ID)
			return nil
		} else if err != nil {
			return err
		}
		if status == domain.PartyStatusDeleted {
			slog.Info("soft-deleted party erased", "id", payload.ID)
			return nil
		}

		// Written after the erase scrubbed the outbox: the events carry the id and the states only, and
		// the scrub keeps them (they are what the deletion saga needs).
		if err := h.publishEvent(txCtx, EvtPartyDeleted, map[string]any{"id": payload.ID}); err != nil {
			return err
		}
		if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
			"id":       payload.ID,
			"oldState": domain.PartyStatusDeletionPending,
			"newState": domain.PartyStatusDeleted,
		}); err != nil {
			return err
		}

		slog.Info("party deletion finalized (hard erase)", "id", payload.ID)
		return nil
	})
}

func (h *Handlers) HandleCancelDeletion(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload DeletePartyPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload: %w", err)
	}
	payload.ID = partyid.Canonical(payload.ID)

	return h.tm.Run(ctx, func(txCtx context.Context) error {
		party, err := h.repo.GetParty(txCtx, payload.ID)
		if err != nil {
			return err
		}

		if party.Status != string(domain.PartyStatusDeletionPending) {
			return nil
		}

		// Revert to Active
		newStatus := string(domain.PartyStatusActive)

		if party.Type == domain.PartyTypeIndividual {
			ind, err := h.loadIndividual(txCtx, payload.ID)
			if err != nil {
				return err
			}
			ind.Status = newStatus
			if err := h.repo.UpdateIndividual(txCtx, ind); err != nil {
				return fmt.Errorf("failed to cancel deletion (ind): %w", err)
			}
		} else {
			org, err := h.loadOrganization(txCtx, payload.ID)
			if err != nil {
				return err
			}
			org.Status = newStatus
			if err := h.repo.UpdateOrganization(txCtx, org); err != nil {
				return fmt.Errorf("failed to cancel deletion (org): %w", err)
			}
		}

		if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
			"id":       payload.ID,
			"oldState": domain.PartyStatusDeletionPending,
			"newState": newStatus,
		}); err != nil {
			return err
		}

		slog.Info("party deletion cancelled", "id", payload.ID)
		return nil
	})
}

func (h *Handlers) HandleCustomerCreated(ctx context.Context, d amqp.Delivery) error {
	var payload struct {
		ID      string `json:"id"`
		PartyID string `json:"partyId"`
	}
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return err
	}

	payload.PartyID = partyid.Canonical(payload.PartyID)
	if payload.PartyID == "" {
		return nil
	}

	return h.tm.Run(ctx, func(txCtx context.Context) error {
		// A late event of an erased person must not touch (or relink) anything: acknowledge it without
		// writing (PERSONAL_DATA.md 4.5). The check runs under the lock of the erase.
		erased, err := h.repo.IsErased(txCtx, payload.PartyID)
		if err != nil {
			return fmt.Errorf("failed to check the erasure ledger for party %s: %w", payload.PartyID, err)
		}
		if erased {
			slog.Info("ignoring customer created for an erased party", "party_id", payload.PartyID)
			return nil
		}

		// Check if party is in deletion pending
		party, err := h.repo.GetParty(txCtx, payload.PartyID)
		if errors.Is(err, domain.ErrNotFound) {
			// The party is gone: nothing to protect from deletion, ack.
			return nil
		}
		if err != nil {
			// A database error is transient: fail the transaction so the event is not lost.
			return fmt.Errorf("failed to load party %s: %w", payload.PartyID, err)
		}

		if party.Status == string(domain.PartyStatusDeletionPending) {
			slog.Info("detecting race condition: customer created for pending deletion party. aborting deletion.", "party_id", payload.PartyID)

			// Revert to Active
			newStatus := string(domain.PartyStatusActive)
			if party.Type == domain.PartyTypeIndividual {
				ind, err := h.loadIndividual(txCtx, payload.PartyID)
				if err != nil {
					return err
				}
				ind.Status = newStatus
				if err := h.repo.UpdateIndividual(txCtx, ind); err != nil {
					slog.Error("failed to revert party status (ind)", "error", err)
					return err
				}
			} else {
				org, err := h.loadOrganization(txCtx, payload.PartyID)
				if err != nil {
					return err
				}
				org.Status = newStatus
				if err := h.repo.UpdateOrganization(txCtx, org); err != nil {
					slog.Error("failed to revert party status (org)", "error", err)
					return err
				}
			}

			if err := h.publishEvent(txCtx, EvtPartyStateChange, map[string]any{
				"id":       payload.PartyID,
				"oldState": domain.PartyStatusDeletionPending,
				"newState": newStatus,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (h *Handlers) HandleGetParty(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload GetPartyPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal GetPartyPayload: %w", err)
	}
	payload.ID = partyid.Canonical(payload.ID)

	if payload.ID == "" {
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, domain.ErrIDRequired))
	}

	party, err := h.repo.GetParty(ctx, payload.ID)
	if err != nil {
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
	}

	if party.Type == domain.PartyTypeIndividual {
		ind, err := h.repo.GetIndividual(ctx, payload.ID)
		if err != nil {
			return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
		}
		return h.replyTo(ctx, d, ind)
	}
	org, err := h.repo.GetOrganization(ctx, payload.ID)
	if err != nil {
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
	}
	return h.replyTo(ctx, d, org)
}

// HandlePurgeParty is the manual command for a party in Deleted, and the way to remove the parties
// that earlier releases soft-deleted. It goes through the same erase as the finalisation
// (ErasePerson: rows, attachment bytes, audit, outbox, tombstone, confirmation), so nothing it removes
// is left in a copy and the removal is confirmed. It is idempotent: a party that is already erased is
// confirmed again and the reply is the same "purged".
func (h *Handlers) HandlePurgeParty(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload DeletePartyPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal PurgePartyPayload: %w", err)
	}
	payload.ID = partyid.Canonical(payload.ID)
	if payload.ID == "" {
		return domain.ErrIDRequired
	}

	// A party that is gone is left to the erase, which answers "purged" for one it erased before and
	// not found for one that never existed.
	party, err := h.repo.GetParty(ctx, payload.ID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
	case err != nil:
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
	case party.Status != string(domain.PartyStatusDeleted):
		return h.replyTo(ctx, d, map[string]string{"error": "party must be in Deleted status to be permanently removed"})
	}

	if err := h.tm.Run(ctx, func(txCtx context.Context) error {
		_, err := h.repo.ErasePerson(txCtx, payload.ID, domain.PartyStatusDeleted)
		return err
	}); err != nil {
		if errors.Is(err, domain.ErrNotErasable) {
			return h.replyTo(ctx, d, map[string]string{"error": "party must be in Deleted status to be permanently removed"})
		}
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
	}

	slog.Info("party permanently erased", "party_id", payload.ID)
	return h.replyTo(ctx, d, map[string]string{"status": "purged", "id": payload.ID})
}

// sweepBatch is how many soft-deleted parties one page of EraseDeletedParties reads.
const sweepBatch = 100

// EraseDeletedParties hard-erases every party still in Deleted, the soft-deleted parties of the
// releases before the hard erase (PERSONAL_DATA.md 3.2: no soft-deleted personal data remains). It
// runs at start; each party is its own transaction and a failure is logged and skipped (the next start
// retries it), so one bad row never blocks the rest. A party another replica erased first (its ledger
// entry exists) is skipped, not confirmed twice. It returns how many it erased and how many failed.
func (h *Handlers) EraseDeletedParties(ctx context.Context) (erased, failed int, err error) {
	after := ""
	for {
		ids, err := h.repo.DeletedPartyIDs(ctx, after, sweepBatch)
		if err != nil {
			return erased, failed, err
		}
		for _, id := range ids {
			after = id
			skipped := false
			if err := h.tm.Run(ctx, func(txCtx context.Context) error {
				// IsErased takes the person's lock, which the transaction keeps until it commits. A
				// sweep on another replica that won the lock has erased (and confirmed) the party by
				// now: its ledger entry exists, so this one skips it instead of confirming it again.
				done, err := h.repo.IsErased(txCtx, id)
				if err != nil || done {
					skipped = done
					return err
				}
				_, err = h.repo.ErasePerson(txCtx, id, domain.PartyStatusDeleted)
				return err
			}); err != nil {
				slog.Error("failed to erase a soft-deleted party", "party_id", id, "error", err)
				failed++
				continue
			}
			if skipped {
				slog.Info("soft-deleted party already erased by another replica", "party_id", id)
				continue
			}
			erased++
		}
		if len(ids) < sweepBatch {
			return erased, failed, nil
		}
	}
}

func (h *Handlers) HandleSearchParty(ctx context.Context, d amqp.Delivery) error {
	ctx = h.extractUser(ctx, d)
	var payload SearchPartyPayload
	if err := json.Unmarshal(d.Body, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal SearchPartyPayload: %w", err)
	}

	criteria := make(map[string]any)
	if payload.Search != nil {
		criteria["search"] = *payload.Search
	}
	if payload.Name != nil {
		criteria["name"] = *payload.Name
	}
	if payload.GivenName != nil {
		criteria["given_name"] = *payload.GivenName
	}
	if payload.FamilyName != nil {
		criteria["family_name"] = *payload.FamilyName
	}
	if payload.TradingName != nil {
		criteria["trading_name"] = *payload.TradingName
	}
	if payload.Type != nil {
		criteria["type"] = *payload.Type
	}
	if payload.ExternalReference != nil {
		criteria["externalReference"] = *payload.ExternalReference
	}
	if payload.Email != nil {
		criteria["email"] = *payload.Email
	}
	if payload.Status != nil {
		criteria["status"] = *payload.Status
	}

	parties, err := h.repo.SearchParties(ctx, criteria)
	if err != nil {
		return h.replyTo(ctx, d, logAndReply(ctx, d.CorrelationId, err))
	}

	// Fetch full details for each party (Individual or Organization)
	result := make([]any, 0, len(parties))
	for _, party := range parties {
		if party.Type == domain.PartyTypeIndividual {
			ind, err := h.repo.GetIndividual(ctx, party.ID)
			if err != nil {
				slog.Warn("failed to get individual details", "id", party.ID, "error", err)
				result = append(result, party) // fallback to base party
				continue
			}
			result = append(result, ind)
		} else if party.Type == domain.PartyTypeOrganization {
			org, err := h.repo.GetOrganization(ctx, party.ID)
			if err != nil {
				slog.Warn("failed to get organization details", "id", party.ID, "error", err)
				result = append(result, party) // fallback to base party
				continue
			}
			result = append(result, org)
		} else {
			result = append(result, party)
		}
	}

	return h.replyTo(ctx, d, result)
}

// --- Helpers ---

func (h *Handlers) publishEvent(ctx context.Context, routingKey string, event any) error {
	if h.eventPublisher == nil {
		slog.Warn("eventPublisher is nil, skipping event publishing", "routingKey", routingKey)
		return nil
	}
	if err := h.eventPublisher.Publish(ctx, EventExchange, routingKey, event); err != nil {
		slog.Error("failed to publish event", "routingKey", routingKey, "error", err)
		return err
	}
	return nil
}

func (h *Handlers) replyTo(ctx context.Context, d amqp.Delivery, response any) error {
	if d.ReplyTo == "" {
		slog.Debug("no ReplyTo queue specified, skipping reply")
		return nil
	}

	if d.CorrelationId != "" {
		ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, d.CorrelationId)
	}

	if h.rpcPublisher == nil {
		slog.Warn("rpcPublisher is nil, cannot reply")
		return nil
	}

	return h.rpcPublisher.Publish(ctx, "", d.ReplyTo, response)
}

func (h *Handlers) extractUser(ctx context.Context, d amqp.Delivery) context.Context {
	if user, ok := d.Headers["user"].(string); ok && user != "" {
		ctx = context.WithValue(ctx, domain.UserContextKey, user)
	}
	if auth, ok := d.Headers["Authorization"].(string); ok && auth != "" {
		ctx = context.WithValue(ctx, domain.AuthContextKey, auth)
	}
	return ctx
}
func (h *Handlers) mapContactMediums(dtos []ContactMediumDTO, partyID string) []domain.ContactMedium {
	res := make([]domain.ContactMedium, 0, len(dtos))
	for _, dto := range dtos {
		id := dto.ID
		if id == "" {
			id = uuid.New().String()
		}
		res = append(res, domain.ContactMedium{
			ID:              id,
			PartyID:         partyID,
			MediumType:      dto.MediumType,
			Preferred:       dto.Preferred,
			Value:           dto.Value,
			Street1:         dto.Street1,
			Street2:         dto.Street2,
			City:            dto.City,
			StateOrProvince: dto.StateOrProvince,
			Postcode:        dto.Postcode,
			Country:         dto.Country,
		})
	}
	return res
}

func (h *Handlers) mapIdentifications(dtos []IdentificationDTO, partyID string) []domain.Identification {
	res := make([]domain.Identification, 0, len(dtos))
	for _, dto := range dtos {
		var issuingDate time.Time
		if dto.IssuingDate != "" {
			issuingDate, _ = time.Parse(time.RFC3339, dto.IssuingDate)
		}
		id := dto.ID
		if id == "" {
			id = uuid.New().String()
		}
		res = append(res, domain.Identification{
			ID:                 id,
			PartyID:            partyID,
			IdentificationType: dto.IdentificationType,
			IdentificationID:   dto.IdentificationID,
			IssuingAuthority:   dto.IssuingAuthority,
			IssuingDate:        issuingDate,
		})
	}
	return res
}

func (h *Handlers) mapRelatedParties(dtos []RelatedPartyDTO, partyID string) []domain.RelatedParty {
	res := make([]domain.RelatedParty, 0, len(dtos))
	for _, dto := range dtos {
		res = append(res, domain.RelatedParty{
			ID:               dto.ID,
			PartyID:          partyID,
			RelatedPartyID:   partyid.Canonical(dto.RelatedPartyID),
			RelatedPartyName: dto.RelatedPartyName,
			Role:             dto.Role,
			Permissions:      dto.Permissions,
		})
	}
	return res
}

func (h *Handlers) mapCharacteristics(dtos []CharacteristicDTO, partyID string) []domain.PartyCharacteristic {
	res := make([]domain.PartyCharacteristic, 0, len(dtos))
	for _, dto := range dtos {
		res = append(res, domain.PartyCharacteristic{
			ID:        dto.ID,
			PartyID:   partyID,
			Name:      dto.Name,
			Value:     dto.Value,
			ValueType: dto.ValueType,
		})
	}
	return res
}

func (h *Handlers) mapExternalReferences(dtos []ExternalReferenceDTO, partyID string) []domain.ExternalReference {
	var results []domain.ExternalReference
	for _, dto := range dtos {
		if dto.ID == "" {
			dto.ID = uuid.New().String()
		}
		results = append(results, domain.ExternalReference{
			ID:                  dto.ID,
			PartyID:             partyID,
			ExternalSystemID:    dto.ExternalSystemID,
			ExternalReferenceID: dto.ExternalReferenceID,
			CreatedAt:           time.Now().UTC(),
			UpdatedAt:           time.Now().UTC(),
		})
	}
	return results
}

func (h *Handlers) mapTaxExemptions(dtos []TaxExemptionDTO, partyID string) []domain.TaxExemption {
	var results []domain.TaxExemption
	for _, dto := range dtos {
		if dto.ID == "" {
			dto.ID = uuid.New().String()
		}
		var start, end time.Time
		if dto.ValidForStart != "" {
			start, _ = time.Parse(time.RFC3339, dto.ValidForStart)
		}
		var endPtr *time.Time
		if dto.ValidForEnd != "" {
			end, _ = time.Parse(time.RFC3339, dto.ValidForEnd)
			endPtr = &end
		}

		results = append(results, domain.TaxExemption{
			ID:                  dto.ID,
			PartyID:             partyID,
			CertificateNumber:   dto.CertificateNumber,
			IssuingJurisdiction: dto.IssuingJurisdiction,
			ValidForStart:       start,
			ValidForEnd:         endPtr,
			CreatedAt:           time.Now().UTC(),
			UpdatedAt:           time.Now().UTC(),
		})
	}
	return results
}

// validateAttachments rejects any attachment whose url is not an absolute http(s) URL, or whose
// refType/refId is not a safe reference. An attachment that echoes a stored one is not validated
// again (see isStoredAttachment), so resending the stored attachments on an edit is not blocked
// by a legacy value; pass nil on create. Two more rules keep a request from being silently
// reinterpreted: a url on an attachment that is already stored is rejected
// (ErrAttachmentURLOnStored, the stored reference is never rewritten), and a new attachment must
// carry a url, uploaded content or a refId (ErrAttachmentSourceRequired).
func validateAttachments(dtos []AttachmentDTO, stored []domain.Attachment) error {
	for _, dto := range dtos {
		if isStoredAttachment(dto, stored) {
			continue
		}
		if err := domain.ValidateAttachmentURL(dto.URL); err != nil {
			return err
		}
		if err := domain.ValidateAttachmentRef(dto.RefType, dto.RefID); err != nil {
			return err
		}
		if hasStoredID(dto, stored) {
			if dto.URL != "" {
				return domain.ErrAttachmentURLOnStored
			}
		} else if dto.URL == "" && len(dto.Content) == 0 && dto.RefID == "" {
			return domain.ErrAttachmentSourceRequired
		}
	}
	return nil
}

// isStoredAttachment reports whether dto is byte-identical to a stored attachment: the same id
// and the same name, mimeType, attachmentType, refType and refId, with no url and no uploaded
// content (neither is part of what the API returns for a stored attachment). Any difference makes
// it a new or changed attachment, which is validated in full.
func isStoredAttachment(dto AttachmentDTO, stored []domain.Attachment) bool {
	if dto.ID == "" || dto.URL != "" || len(dto.Content) > 0 {
		return false
	}
	return slices.ContainsFunc(stored, func(a domain.Attachment) bool {
		return a.ID == dto.ID && a.Name == dto.Name && a.MimeType == dto.MimeType &&
			a.AttachmentType == dto.AttachmentType && a.RefType == dto.RefType && a.RefID == dto.RefID
	})
}

// hasStoredID reports whether dto carries the id of a stored attachment (whatever else it changes).
func hasStoredID(dto AttachmentDTO, stored []domain.Attachment) bool {
	return dto.ID != "" && slices.ContainsFunc(stored, func(a domain.Attachment) bool { return a.ID == dto.ID })
}

func (h *Handlers) mapAttachments(dtos []AttachmentDTO, partyID string) []domain.Attachment {
	var results []domain.Attachment
	for _, dto := range dtos {
		if dto.ID == "" {
			dto.ID = uuid.New().String()
		}

		// If URL is provided and RefType/ID are missing, assume S3
		if dto.RefType == "" {
			if dto.URL != "" {
				dto.RefType = "S3"
				dto.RefID = dto.URL
			} else {
				dto.RefType = "Internal"
			}
		}

		results = append(results, domain.Attachment{
			ID:             dto.ID,
			OwnerID:        partyID,
			Name:           dto.Name,
			MimeType:       dto.MimeType,
			AttachmentType: dto.AttachmentType,
			RefType:        dto.RefType,
			RefID:          dto.RefID,
			ContentData:    dto.Content, // Transferred for repository processing
			CreatedAt:      time.Now().UTC(),
			UpdatedAt:      time.Now().UTC(),
		})
	}
	return results
}
