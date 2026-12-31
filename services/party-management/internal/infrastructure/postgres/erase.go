package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/services/party-management/internal/domain"
	"tmf/services/party-management/internal/partyid"
)

// serviceName is the service as the erasure confirmation and the system audit user name it.
const serviceName = "party-management"

// erasedName is what the reference other parties hold to an erased person keeps instead of the name.
const erasedName = ""

// scrubSQL scrubs the outbox rows that name the person (PERSONAL_DATA.md 4.9): the rows of the party
// itself (payload id) and the rows of another party that list it as a related party (the name of the
// person sits in the payload). The evt.party.deleted and evt.party.stateChange rows carry the id and
// the states only and are what the deletion saga needs, so they are never scrubbed. $1 is the party id.
var scrubSQL, _ = erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{
	// No "@" operator (containment): gorm reads an "@" in a statement as a named parameter.
	Match: `payload->>'id' = $1 OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(payload->'relatedParties') = 'array' THEN payload->'relatedParties' ELSE '[]'::jsonb END) AS rp(item) WHERE rp.item->>'relatedPartyId' = $1)`,
	Keep:  `routing_key IN ('evt.party.deleted', 'evt.party.stateChange')`,
})

// eraseTable is one table of the person, deleted by the erase; the statements are constants, the id
// is the only parameter.
type eraseTable struct{ name, sql string }

// eraseTables lists the tables of the person, children first (the foreign keys cascade as well, so a
// table added later is still removed, but its rows would not be counted here). Every statement names
// the column that holds the party id.
var eraseTables = []eraseTable{
	{"attachment_contents", `DELETE FROM attachment_contents WHERE party_id = ?`},
	{"party_attachments", `DELETE FROM party_attachments WHERE owner_id = ?`},
	{"party_contact_mediums", `DELETE FROM party_contact_mediums WHERE party_id = ?`},
	{"identifications", `DELETE FROM identifications WHERE party_id = ?`},
	{"related_parties", `DELETE FROM related_parties WHERE party_id = ?`},
	{"party_characteristics", `DELETE FROM party_characteristics WHERE party_id = ?`},
	{"external_references", `DELETE FROM external_references WHERE party_id = ?`},
	{"party_tax_exemptions", `DELETE FROM party_tax_exemptions WHERE party_id = ?`},
	{"individuals", `DELETE FROM individuals WHERE id = ?`},
	{"organizations", `DELETE FROM organizations WHERE id = ?`},
	{"parties", `DELETE FROM parties WHERE id = ?`},
}

// lockPerson serialises, for the transaction, everything that writes one person against that
// person's erase: the erase takes the same lock before it writes the ledger.
func lockPerson(tx *gorm.DB, ref string) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", ref).Error
}

// erasedUnderLock takes the person's lock and reads the ledger.
func (r *PartyRepository) erasedUnderLock(tx *gorm.DB, partyID string) (bool, error) {
	ref := r.keys.CustomerRef(partyID)
	if err := lockPerson(tx, ref); err != nil {
		return false, err
	}
	var erased bool
	err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&erased).Error
	return erased, err
}

// IsErased implements domain.Repository.
func (r *PartyRepository) IsErased(ctx context.Context, id string) (bool, error) {
	id = partyid.Canonical(id)
	var erased bool
	err := r.withUser(ctx, func(tx *gorm.DB) (err error) {
		erased, err = r.erasedUnderLock(tx, id)
		return err
	})
	return erased, err
}

// DeletedPartyIDs implements domain.Repository.
func (r *PartyRepository) DeletedPartyIDs(ctx context.Context, after string, limit int) ([]string, error) {
	var ids []string
	err := GetTx(ctx, r.db).Table("parties").
		Where("status = ? AND id > ?", string(domain.PartyStatusDeleted), after).
		Order("id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

// ErasePerson implements domain.Repository (PERSONAL_DATA.md 4.3, 4.6, 4.8, 4.9, 4.10 and section 3.2):
// one transaction, joined to the caller's when ctx holds one, run as the system user so the rows it
// audits never name the user of the command. Order: the advisory lock, the party row under its lock
// (the same order an update takes), the status check, the deletes, the references other parties hold,
// then, after the data change (the audit trigger copies the old row), the audit redaction, the outbox
// scrub, the tombstone and the confirmation in the outbox.
func (r *PartyRepository) ErasePerson(ctx context.Context, id string, erasable ...domain.PartyStatus) (domain.ErasureResult, error) {
	id = partyid.Canonical(id)
	if err := erasure.ValidateCustomerID(id); err != nil {
		return domain.ErasureResult{}, err
	}
	ref := r.keys.CustomerRef(id)
	tombstone := erasure.NewTombstoneID()
	res := domain.ErasureResult{Counts: map[string]int64{}}
	err := r.withActor(ctx, audituser.SystemUser(serviceName), func(tx *gorm.DB) error {
		if err := lockPerson(tx, ref); err != nil {
			return err
		}
		var p partyModel
		err := tx.Table("parties").Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).First(&p).Error
		switch {
		case err == nil:
			if !slices.Contains(erasable, domain.PartyStatus(p.Status)) {
				return domain.ErrNotErasable
			}
			res.Found = true
		case errors.Is(err, gorm.ErrRecordNotFound):
			// Gone: a rerun is confirmed again, a party that never existed leaves no tombstone.
			var erased bool
			if err := tx.Raw(erasure.LedgerCheckSQL, ref).Scan(&erased).Error; err != nil {
				return err
			}
			if !erased {
				return domain.ErrNotFound
			}
		default:
			return err
		}
		return r.eraseRows(tx, id, ref, tombstone, &res)
	})
	if err != nil {
		return domain.ErasureResult{}, fmt.Errorf("db erase party failed: %w", err)
	}
	return res, nil
}

// eraseRows is the body of the erase once the party is known to be erasable or already erased.
func (r *PartyRepository) eraseRows(tx *gorm.DB, id, ref, tombstone string, res *domain.ErasureResult) error {
	if err := noteExternalObjects(tx, id, ref, res); err != nil {
		return err
	}
	for _, t := range eraseTables {
		del := tx.Exec(t.sql, id)
		if del.Error != nil {
			return del.Error
		}
		res.Counts[t.name] = del.RowsAffected
	}
	// Other parties' references to the person: the name goes, the link points at the tombstone.
	inbound := tx.Exec(`UPDATE related_parties SET related_party_id = ?, related_party_name = ? WHERE related_party_id = ?`, tombstone, erasedName, id)
	if inbound.Error != nil {
		return inbound.Error
	}
	res.Counts["related_parties_inbound"] = inbound.RowsAffected
	var auditRows int64
	if err := tx.Raw(erasure.AuditRedactSQL, id, tombstone).Scan(&auditRows).Error; err != nil {
		return err
	}
	res.Counts["audit.logged_actions"] = auditRows
	scrub := tx.Exec(scrubSQL, id, erasure.IntervalArg(r.retention))
	if scrub.Error != nil {
		return scrub.Error
	}
	res.Counts["outbox_events"] = scrub.RowsAffected
	if err := tx.Exec(erasure.LedgerInsertSQL, ref).Error; err != nil {
		return err
	}
	return r.confirm(tx, id, *res)
}

// externalCountKey is the count in the confirmation of the attachment objects held outside this
// database (ref_type S3, a URL or a key): the erase removes the rows that point to them, not the objects.
const externalCountKey = "external_attachments_left"

// noteExternalObjects, before the rows go, counts the person's attachments that live in an external
// store and logs their references once, so the operator can delete the objects by hand
// (docs/ERASURE_RUNBOOK.md, party-management section). The log names the person by the erasure
// reference (the hash the confirmation carries), never by the id. It is written inside the transaction
// (a rolled-back erase is retried and logs again) because the rows are gone after the commit.
func noteExternalObjects(tx *gorm.DB, id, ref string, res *domain.ErasureResult) error {
	var refs []string
	if err := tx.Raw(`SELECT ref_id FROM party_attachments WHERE owner_id = ? AND ref_type <> 'Internal' ORDER BY ref_id`, id).Scan(&refs).Error; err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	res.Counts[externalCountKey] = int64(len(refs))
	slog.Warn("erased party left external attachment objects to delete by hand", "customerRef", ref, "objects", refs)
	return nil
}

// confirm stores the confirmation of the erase in the outbox, in the erase transaction: the relay
// publishes it to privacy.events (outbox_worker.go), at least once. It carries no user header.
func (r *PartyRepository) confirm(tx *gorm.DB, id string, res domain.ErasureResult) error {
	outcome := erasure.OutcomeNothingFound
	if res.Found {
		outcome = erasure.OutcomeErased
	}
	// Neither can fail: the id was validated before the transaction, the outcome and the time are fixed,
	// and a struct of strings, a time and a map of counts always marshals.
	c, _ := erasure.NewConfirmation(r.keys, serviceName, id, outcome, time.Now(), res.Counts)
	payload, _ := c.Payload()
	return tx.Create(&outboxEventModel{
		ID: uuid.NewString(), RoutingKey: erasure.ConfirmationRoutingKey, Payload: json.RawMessage(payload),
		Headers: json.RawMessage(`{}`), Status: string(domain.StatusPending),
	}).Error
}
