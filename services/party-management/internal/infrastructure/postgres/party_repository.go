package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/party-management/internal/domain"
	"tmf/services/party-management/internal/partyid"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PartyRepository struct {
	db        *gorm.DB
	keys      *erasure.Keys
	retention time.Duration
}

// NewPartyRepository returns the PostgreSQL repository. keys turn a party id into the customer_ref of
// the tombstone ledger and the erasure confirmation (PERSONAL_DATA.md 4.5, 4.10); outboxRetention is
// the age the outbox pruner deletes PUBLISHED rows at (an erase scrubs the younger ones).
func NewPartyRepository(db *gorm.DB, keys *erasure.Keys, outboxRetention time.Duration) *PartyRepository {
	return &PartyRepository{db: db, keys: keys, retention: outboxRetention}
}

func (r *PartyRepository) GetParty(ctx context.Context, id string) (*domain.Party, error) {
	id = partyid.Canonical(id)
	var m partyModel
	if err := GetTx(ctx, r.db).
		Preload("ContactMediums").
		Preload("Identifications").
		Preload("RelatedParties").
		Preload("Characteristics").
		Preload("ExternalReferences").
		Preload("TaxExemptions").
		Preload("Attachments").
		First(&m, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, domain.ErrNotFound
		}
		return nil, err
	}

	p := m.toDomain()
	return &p, nil
}

func (r *PartyRepository) CreateIndividual(ctx context.Context, ind *domain.Individual) error {
	ind.ID = partyid.Canonical(ind.ID)
	return r.writeParty(ctx, ind.ID, func(tx *gorm.DB) error {
		// 1. Create the base party row; the child collections are written by updateSubResources.
		partyBase := partyToModel(ind.Party)

		if err := tx.Create(&partyBase).Error; err != nil {
			return err
		}

		// Sync back generated fields (CreatedAt, UpdatedAt)
		ind.CreatedAt = partyBase.CreatedAt
		ind.UpdatedAt = partyBase.UpdatedAt

		individualSpecifics := map[string]any{
			"id":          ind.ID,
			"given_name":  ind.GivenName,
			"family_name": ind.FamilyName,
			"middle_name": ind.MiddleName,
			"birth_date":  ind.BirthDate,
			"gender":      ind.Gender,
		}

		if err := tx.Table("individuals").Create(individualSpecifics).Error; err != nil {
			return err
		}

		// 3. Create Sub-resources (using original ind with data)
		if err := r.updateSubResources(tx, ind.ID, &ind.Party); err != nil {
			return err
		}

		return nil
	})
}

func (r *PartyRepository) GetIndividual(ctx context.Context, id string) (*domain.Individual, error) {
	id = partyid.Canonical(id)
	var ind domain.Individual

	err := GetTx(ctx, r.db).Transaction(func(tx *gorm.DB) error {
		// Fetch Party with sub-resources
		var base partyModel
		if err := tx.Table("parties").
			Preload("ContactMediums").
			Preload("Identifications").
			Preload("RelatedParties").
			Preload("Characteristics").
			Preload("ExternalReferences").
			Preload("TaxExemptions").
			Preload("Attachments").
			Where("id = ?", id).First(&base).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return domain.ErrNotFound
			}
			return err
		}
		ind.Party = base.toDomain()

		// Fetch Individual specifics
		type IndSpecifics struct {
			GivenName  string
			FamilyName string
			MiddleName string
			BirthDate  string
			Gender     string
		}
		var specifics IndSpecifics
		if err := tx.Table("individuals").Where("id = ?", id).First(&specifics).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return domain.ErrNotFound // Should not happen if party exists, but for safety
			}
			return err
		}

		ind.GivenName = specifics.GivenName
		ind.FamilyName = specifics.FamilyName
		ind.MiddleName = specifics.MiddleName
		ind.BirthDate = specifics.BirthDate
		ind.Gender = specifics.Gender
		return nil
	})

	if err != nil {
		return nil, err
	}

	_ = r.loadAttachmentContents(ctx, &ind.Party)

	return &ind, nil
}

func (r *PartyRepository) CreateOrganization(ctx context.Context, org *domain.Organization) error {
	org.ID = partyid.Canonical(org.ID)
	return r.writeParty(ctx, org.ID, func(tx *gorm.DB) error {
		// 1. Create the base party row; the child collections are written by updateSubResources.
		partyBase := partyToModel(org.Party)

		if err := tx.Create(&partyBase).Error; err != nil {
			return err
		}

		// Sync back
		org.CreatedAt = partyBase.CreatedAt
		org.UpdatedAt = partyBase.UpdatedAt

		orgSpecifics := map[string]any{
			"id":                org.ID,
			"trading_name":      org.TradingName,
			"is_legal_entity":   org.IsLegalEntity,
			"organization_type": org.OrganizationType,
		}

		if err := tx.Table("organizations").Create(orgSpecifics).Error; err != nil {
			return err
		}

		// 3. Create Sub-resources
		if err := r.updateSubResources(tx, org.ID, &org.Party); err != nil {
			return err
		}

		return nil
	})
}

func (r *PartyRepository) GetOrganization(ctx context.Context, id string) (*domain.Organization, error) {
	id = partyid.Canonical(id)
	var org domain.Organization

	err := GetTx(ctx, r.db).Transaction(func(tx *gorm.DB) error {
		var base partyModel
		if err := tx.Table("parties").
			Preload("ContactMediums").
			Preload("Identifications").
			Preload("RelatedParties").
			Preload("Characteristics").
			Preload("ExternalReferences").
			Preload("TaxExemptions").
			Preload("Attachments").
			Where("id = ?", id).First(&base).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return domain.ErrNotFound
			}
			return err
		}
		org.Party = base.toDomain()

		type OrgSpecifics struct {
			TradingName      string
			IsLegalEntity    bool
			OrganizationType string
		}
		var specifics OrgSpecifics
		if err := tx.Table("organizations").Where("id = ?", id).First(&specifics).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return domain.ErrNotFound
			}
			return err
		}

		org.TradingName = specifics.TradingName
		org.IsLegalEntity = specifics.IsLegalEntity
		org.OrganizationType = specifics.OrganizationType
		return nil
	})

	if err != nil {
		return nil, err
	}

	_ = r.loadAttachmentContents(ctx, &org.Party)

	return &org, nil
}

func (r *PartyRepository) UpdateIndividual(ctx context.Context, ind *domain.Individual) error {
	ind.ID = partyid.Canonical(ind.ID)
	return r.writeParty(ctx, ind.ID, func(tx *gorm.DB) error {
		// 1. Update Party (base)
		base := partyToModel(ind.Party)
		result := tx.Table("parties").Where("id = ?", ind.ID).Updates(&base)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return domain.ErrNotFound
		}

		// 2. Update/Create Individual specifics
		individualSpecifics := map[string]any{
			"id":          ind.ID,
			"given_name":  ind.GivenName,
			"family_name": ind.FamilyName,
			"middle_name": ind.MiddleName,
			"birth_date":  ind.BirthDate,
			"gender":      ind.Gender,
		}

		// Check if exists in individuals
		var count int64
		tx.Table("individuals").Where("id = ?", ind.ID).Count(&count)
		if count > 0 {
			if err := tx.Table("individuals").Where("id = ?", ind.ID).Updates(individualSpecifics).Error; err != nil {
				return err
			}
		} else {
			// Migration: Create new individual record
			if err := tx.Table("individuals").Create(individualSpecifics).Error; err != nil {
				return err
			}
			// Clean up organization if exists
			if err := tx.Table("organizations").Where("id = ?", ind.ID).Delete(nil).Error; err != nil {
				return err
			}
		}

		// 3. Update Sub-resources (Replace Strategy)
		if err := r.updateSubResources(tx, ind.ID, &ind.Party); err != nil {
			return err
		}

		return nil
	})
}

func (r *PartyRepository) UpdateOrganization(ctx context.Context, org *domain.Organization) error {
	org.ID = partyid.Canonical(org.ID)
	return r.writeParty(ctx, org.ID, func(tx *gorm.DB) error {
		// 1. Update Party (base)
		base := partyToModel(org.Party)
		result := tx.Table("parties").Where("id = ?", org.ID).Updates(&base)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return domain.ErrNotFound
		}

		// 2. Update/Create Organization specifics
		orgSpecifics := map[string]any{
			"id":                org.ID,
			"trading_name":      org.TradingName,
			"is_legal_entity":   org.IsLegalEntity,
			"organization_type": org.OrganizationType,
		}

		// Check if exists in organizations
		var count int64
		tx.Table("organizations").Where("id = ?", org.ID).Count(&count)
		if count > 0 {
			if err := tx.Table("organizations").Where("id = ?", org.ID).Updates(orgSpecifics).Error; err != nil {
				return err
			}
		} else {
			// Migration: Create new organization record
			if err := tx.Table("organizations").Create(orgSpecifics).Error; err != nil {
				return err
			}
			// Clean up individual if exists
			if err := tx.Table("individuals").Where("id = ?", org.ID).Delete(nil).Error; err != nil {
				return err
			}
		}

		// 3. Update Sub-resources (Replace Strategy)
		if err := r.updateSubResources(tx, org.ID, &org.Party); err != nil {
			return err
		}

		return nil
	})
}

func (r *PartyRepository) loadAttachmentContents(ctx context.Context, p *domain.Party) error {
	if len(p.Attachments) == 0 {
		return nil
	}
	for i := range p.Attachments {
		att := &p.Attachments[i]
		if att.RefType == "Internal" && att.RefID != "" {
			var content attachmentContentModel
			if err := GetTx(ctx, r.db).Table("attachment_contents").Where("id = ? AND party_id = ?", att.RefID, p.ID).First(&content).Error; err != nil {
				continue
			}
			att.ContentData = content.Data
		}
	}
	return nil
}

// emailMatchClause matches contact mediums by type and case-insensitive value.
// Its LOWER(value) and trailing predicate mirror the partial unique index
// uq_party_contact_mediums_email (migration 000012) so the planner can use it.
// Shared with the planner test so the two cannot drift.
const emailMatchClause = "medium_type = ? AND LOWER(value) = LOWER(?) AND value IS NOT NULL AND value <> ''"

func (r *PartyRepository) SearchParties(ctx context.Context, criteria map[string]any) ([]domain.Party, error) {
	var rows []partyModel
	query := GetTx(ctx, r.db).Table("parties")

	// Apply filters
	if val, ok := criteria["type"]; ok {
		query = query.Where("parties.type = ?", val)
	}
	if val, ok := criteria["status"]; ok {
		// Stored capitalised (Deceased); TMF632 spells it lower case. Normalise in Go so the SQL stays an
		// exact match and an index on status stays usable. Unknown values are matched as sent.
		if str, isStr := val.(string); isStr {
			val = domain.CanonicalStatus(str)
		}
		query = query.Where("parties.status = ?", val)
	}

	joinedIndividual := false
	joinedOrganization := false

	// Handle generic search if provided
	if searchVal, ok := criteria["search"]; ok {
		if !joinedIndividual {
			query = query.Joins("LEFT JOIN individuals ON individuals.id = parties.id")
			joinedIndividual = true
		}
		if !joinedOrganization {
			query = query.Joins("LEFT JOIN organizations ON organizations.id = parties.id")
			joinedOrganization = true
		}

		searchTerm := "%" + searchVal.(string) + "%"
		// Search across ID, Type, Names. The id is matched in its canonical form, the one stored.
		query = query.Where("(parties.id = ? OR parties.type ILIKE ? OR individuals.given_name ILIKE ? OR individuals.family_name ILIKE ? OR organizations.trading_name ILIKE ?)",
			partyid.Canonical(searchVal.(string)), searchTerm, searchTerm, searchTerm, searchTerm)
	} else if nameVal, ok := criteria["name"]; ok {
		// Existing Name logic (only used if generic search is NOT present)
		if !joinedIndividual {
			query = query.Joins("LEFT JOIN individuals ON individuals.id = parties.id")
			joinedIndividual = true
		}
		if !joinedOrganization {
			query = query.Joins("LEFT JOIN organizations ON organizations.id = parties.id")
			joinedOrganization = true
		}

		searchTerm := "%" + nameVal.(string) + "%"
		query = query.Where("(individuals.given_name ILIKE ? OR individuals.family_name ILIKE ? OR organizations.trading_name ILIKE ?)", searchTerm, searchTerm, searchTerm)
	}

	// External Reference Search
	if extRefVal, ok := criteria["externalReference"]; ok {
		query = query.Joins("JOIN external_references ON external_references.party_id = parties.id").
			Where("external_references.external_reference_id = ?", extRefVal)
	}

	if val, ok := criteria["given_name"]; ok {
		if !joinedIndividual {
			query = query.Joins("JOIN individuals ON individuals.id = parties.id")
			joinedIndividual = true
		}
		query = query.Where("individuals.given_name = ?", val)
	}
	if val, ok := criteria["family_name"]; ok {
		if !joinedIndividual {
			query = query.Joins("JOIN individuals ON individuals.id = parties.id")
			// unique join
		}
		query = query.Where("individuals.family_name = ?", val)
	}

	if val, ok := criteria["trading_name"]; ok {
		if !joinedOrganization {
			query = query.Joins("JOIN organizations ON organizations.id = parties.id")
			joinedOrganization = true
		}
		query = query.Where("organizations.trading_name = ?", val)
	}

	if val, ok := criteria["is_legal_entity"]; ok {
		if !joinedOrganization {
			query = query.Joins("JOIN organizations ON organizations.id = parties.id")
			// unique join
		}
		query = query.Where("organizations.is_legal_entity = ?", val)
	}

	// Email lookup: match a party owning a contact medium of type "email" with
	// the given value, case-insensitively. LOWER on both sides plus the partial
	// index's own predicate (non-null, non-blank) let the planner use the
	// functional unique index uq_party_contact_mediums_email (migration 000012).
	// A subquery is used (rather than a JOIN) to avoid duplicate party rows
	// when a party has multiple contact mediums.
	if val, ok := criteria["email"]; ok {
		emailSubquery := GetTx(ctx, r.db).Table("party_contact_mediums").
			Select("party_id").
			Where(emailMatchClause, "email", val)
		query = query.Where("parties.id IN (?)", emailSubquery)
	}

	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}

	parties := make([]domain.Party, len(rows))
	for i, row := range rows {
		parties[i] = row.toDomain()
	}
	return parties, nil
}

// Helpers

func (r *PartyRepository) updateSubResources(tx *gorm.DB, partyID string, p *domain.Party) error {
	// Attachments (Split Storage Strategy)
	if err := tx.Delete(&attachmentModel{}, "owner_id = ?", partyID).Error; err != nil {
		return err
	}

	// Attachment bytes are scoped to the owning party (attachment_contents.party_id). A
	// client-supplied refId is never trusted: an Internal attachment without bytes keeps its
	// refId only when that content already belongs to this party, otherwise the refId is
	// derived from the attachment's own id.
	var owned []string
	if err := tx.Table("attachment_contents").Where("party_id = ?", partyID).Pluck("id", &owned).Error; err != nil {
		return err
	}
	ownedSet := make(map[string]bool, len(owned))
	for _, id := range owned {
		ownedSet[id] = true
	}

	// A client-supplied attachment id that another party already uses (as an attachment or as
	// content) is silently replaced by a fresh one instead of being rejected, so the service
	// never says whether a foreign id exists and never echoes it.
	taken, err := foreignAttachmentIDs(tx, partyID, p.Attachments)
	if err != nil {
		return err
	}

	keep := []string{}
	for i := range p.Attachments {
		att := &p.Attachments[i]
		if taken[att.ID] {
			att.ID = ""
		}
		att.ID = newIDIfEmpty(att.ID)
		att.OwnerID = partyID

		switch {
		case len(att.ContentData) > 0:
			att.RefType = "Internal"
			att.RefID = att.ID
			keep = append(keep, att.RefID)
		case att.RefType == "Internal":
			if ownedSet[att.RefID] {
				keep = append(keep, att.RefID)
			} else {
				att.RefID = att.ID
			}
		case att.RefType == "":
			att.RefType = "S3" // Default fallthrough
		}
	}

	// Bytes of attachments that were removed (or never kept) are deleted with them.
	del := tx.Where("party_id = ?", partyID)
	if len(keep) > 0 {
		del = del.Where("id NOT IN ?", keep)
	}
	if err := del.Delete(&attachmentContentModel{}).Error; err != nil {
		return err
	}

	// Writes go in ascending id order (contents, then attachments), the same for every
	// transaction, so two parties that send the same new ids in opposite order wait for each
	// other in one direction only and never deadlock. p.Attachments keeps the caller's order.
	for _, att := range sortedBy(p.Attachments, func(a domain.Attachment) string { return a.RefID }) {
		if len(att.ContentData) == 0 {
			continue
		}
		// Upsert, only over this party's own row: the bytes of an attachment that is re-sent
		// are already stored under this id. A row of another party is never overwritten.
		content := attachmentContentModel{ID: att.RefID, PartyID: partyID, Data: att.ContentData}
		res := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"data"}),
			Where:     clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: "attachment_contents.party_id = ?", Vars: []any{partyID}}}},
		}).Create(&content)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			// Unreachable for ids the party owns or that were freshly generated; a concurrent
			// writer that took the id first lands here. The message carries no id.
			return fmt.Errorf("%w: attachment content is not available", domain.ErrInvalidPayload)
		}
	}

	if len(p.Attachments) > 0 {
		rows := mapSlice(sortedBy(p.Attachments, func(a domain.Attachment) string { return a.ID }), attachmentToModel)
		if err := tx.Create(&rows).Error; err != nil {
			return err
		}
	}

	return r.replaceChildRows(tx, partyID, p)
}

// replaceChildRows replaces the party's contact mediums, identifications, related parties,
// characteristics, external references and tax exemptions, in that table order.
//
// Lock order. Every transaction that writes these tables takes its row locks in the same global
// order: attachment_contents, then party_attachments (both above), then the tables below in the
// order they appear here, and inside each table in ascending id order (replaceRows). Ids are
// chosen by clients, so two parties may send the same ids; a fixed order means they wait for
// each other in one direction only and can never deadlock (SQLSTATE 40P01).
func (r *PartyRepository) replaceChildRows(tx *gorm.DB, partyID string, p *domain.Party) error {
	// Each collection is replaced: delete the party's rows, then insert the current ones. The
	// link (PartyID) and the id (generated when empty, or when it belongs to another party, see
	// claimChildIDs) are written back to the domain value, as the attachments' are, so the
	// caller sees the ids that were stored.
	if err := claimChildIDs(tx, "party_contact_mediums", partyID, p.ContactMediums, func(c *domain.ContactMedium) (*string, *string) { return &c.ID, &c.PartyID }); err != nil {
		return err
	}
	if err := replaceRows(tx, &contactMediumModel{}, "party_id", partyID, mapSlice(p.ContactMediums, contactMediumToModel), func(m contactMediumModel) string { return m.ID }); err != nil {
		return err
	}

	if err := claimChildIDs(tx, "identifications", partyID, p.Identifications, func(c *domain.Identification) (*string, *string) { return &c.ID, &c.PartyID }); err != nil {
		return err
	}
	if err := replaceRows(tx, &identificationModel{}, "party_id", partyID, mapSlice(p.Identifications, identificationToModel), func(m identificationModel) string { return m.ID }); err != nil {
		return err
	}

	if err := claimChildIDs(tx, "related_parties", partyID, p.RelatedParties, func(c *domain.RelatedParty) (*string, *string) { return &c.ID, &c.PartyID }); err != nil {
		return err
	}
	if err := replaceRows(tx, &relatedPartyModel{}, "party_id", partyID, mapSlice(p.RelatedParties, relatedPartyToModel), func(m relatedPartyModel) string { return m.ID }); err != nil {
		return err
	}

	if err := claimChildIDs(tx, "party_characteristics", partyID, p.Characteristics, func(c *domain.PartyCharacteristic) (*string, *string) { return &c.ID, &c.PartyID }); err != nil {
		return err
	}
	if err := replaceRows(tx, &partyCharacteristicModel{}, "party_id", partyID, mapSlice(p.Characteristics, characteristicToModel), func(m partyCharacteristicModel) string { return m.ID }); err != nil {
		return err
	}

	if err := claimChildIDs(tx, "external_references", partyID, p.ExternalReferences, func(c *domain.ExternalReference) (*string, *string) { return &c.ID, &c.PartyID }); err != nil {
		return err
	}
	if err := replaceRows(tx, &externalReferenceModel{}, "party_id", partyID, mapSlice(p.ExternalReferences, externalReferenceToModel), func(m externalReferenceModel) string { return m.ID }); err != nil {
		return err
	}

	if err := claimChildIDs(tx, "party_tax_exemptions", partyID, p.TaxExemptions, func(c *domain.TaxExemption) (*string, *string) { return &c.ID, &c.PartyID }); err != nil {
		return err
	}
	return replaceRows(tx, &taxExemptionModel{}, "party_id", partyID, mapSlice(p.TaxExemptions, taxExemptionToModel), func(m taxExemptionModel) string { return m.ID })
}

// claimChildIDs links every item of a child table to the party and settles its id: an empty id,
// or one that a row of another party already uses, gets a fresh one. A foreign id is thus never
// rejected (a 23505 would tell the caller the id exists) and never echoed; the party's own ids
// are kept. The lookup only reads, so it takes no row lock and does not change the lock order
// of replaceChildRows; the rows are sorted afterwards (replaceRows), by their final ids.
// ref returns the item's id and party id fields.
func claimChildIDs[T any](tx *gorm.DB, table, partyID string, items []T, ref func(*T) (id, party *string)) error {
	ids := make([]string, 0, len(items))
	for i := range items {
		id, party := ref(&items[i])
		*party = partyID
		if *id != "" {
			ids = append(ids, *id)
		}
	}
	taken := map[string]bool{}
	if len(ids) > 0 {
		var found []string
		if err := tx.Table(table).Where("id IN ? AND party_id <> ?", ids, partyID).Pluck("id", &found).Error; err != nil {
			return err
		}
		for _, id := range found {
			taken[id] = true
		}
	}
	for i := range items {
		id, _ := ref(&items[i])
		if taken[*id] {
			*id = ""
		}
		*id = newIDIfEmpty(*id)
	}
	return nil
}

// sortedBy returns a copy of items ordered by key (stable); items itself is left untouched.
func sortedBy[T any](items []T, key func(T) string) []T {
	out := slices.Clone(items)
	slices.SortStableFunc(out, func(a, b T) int { return strings.Compare(key(a), key(b)) })
	return out
}

// foreignAttachmentIDs returns the attachment ids in atts that belong to another party, as an
// attachment row or as stored content. The party's own rows (already deleted for attachments)
// do not count: they are replaced.
func foreignAttachmentIDs(tx *gorm.DB, partyID string, atts []domain.Attachment) (map[string]bool, error) {
	ids := make([]string, 0, len(atts))
	for _, a := range atts {
		if a.ID != "" {
			ids = append(ids, a.ID)
		}
	}
	taken := map[string]bool{}
	if len(ids) == 0 {
		return taken, nil
	}
	var found []string
	if err := tx.Raw(`SELECT id FROM party_attachments WHERE id IN ?
		UNION SELECT id FROM attachment_contents WHERE id IN ? AND party_id <> ?`, ids, ids, partyID).Scan(&found).Error; err != nil {
		return nil, err
	}
	for _, id := range found {
		taken[id] = true
	}
	return taken, nil
}

// replaceRows deletes the rows of model owned by owner and inserts rows (when there are any),
// in ascending id order (see replaceChildRows). rows is not modified: the order is applied to a copy.
func replaceRows[T any](tx *gorm.DB, model *T, ownerColumn, owner string, rows []T, id func(T) string) error {
	if err := tx.Delete(model, ownerColumn+" = ?", owner).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	ordered := sortedBy(rows, id)
	return tx.Create(&ordered).Error
}

// writeParty runs a write on a party in a transaction (withUser) after the late-write guard of
// PERSONAL_DATA.md 4.5: under the advisory lock of the person's ledger ref it checks the tombstone
// ledger, so a command or event that arrives after the erase (a redelivered create, a late update)
// cannot recreate the data, and one that runs concurrently with the erase either commits first (and
// the erase removes it) or finds the ledger entry. fn must not be called for an erased party.
func (r *PartyRepository) writeParty(ctx context.Context, partyID string, fn func(tx *gorm.DB) error) error {
	return r.withUser(ctx, func(tx *gorm.DB) error {
		erased, err := r.erasedUnderLock(tx, partyID)
		if err != nil {
			return err
		}
		if erased {
			return domain.ErrPartyErased
		}
		return fn(tx)
	})
}

// withUser runs fn in a transaction whose audit user is the context's (canonical when it is a uuid,
// so the actor pseudonymisation of an erase, an exact match, finds it: PERSONAL_DATA.md 4.8).
func (r *PartyRepository) withUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	userID, _ := ctx.Value(domain.UserContextKey).(string)
	if userID == "" {
		userID = "unknown"
	}
	return r.withActor(ctx, partyid.Canonical(userID), fn)
}

// withActor runs fn in the transaction of ctx, or in a new one, after setting the audit user the
// triggers record for it.
func (r *PartyRepository) withActor(ctx context.Context, actor string, fn func(tx *gorm.DB) error) error {
	runWithActor := func(tx *gorm.DB) error {
		// Set local session variable for audit trigger
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", actor).Error; err != nil {
			return err
		}
		return fn(tx)
	}

	// Check if we are already in a transaction
	if existingTx, ok := ctx.Value(TxKey).(*gorm.DB); ok {
		// We are in a transaction, reuse it
		return runWithActor(existingTx)
	}

	// No existing transaction, start new one
	db := GetTx(ctx, r.db)

	return db.Transaction(func(tx *gorm.DB) error {
		return runWithActor(tx)
	})
}
