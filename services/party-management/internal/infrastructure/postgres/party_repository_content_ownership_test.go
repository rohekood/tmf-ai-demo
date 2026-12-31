package postgres

import (
	"context"
	"strings"
	"testing"
	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func contentRows(t *testing.T, partyID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, testDB.Raw("SELECT count(*) FROM attachment_contents WHERE party_id = ?", partyID).Scan(&n).Error)
	return n
}

// A client-supplied Internal refId must never expose another party's bytes, whether the owner's
// attachment is live or its content is orphaned.
func TestAttachmentContent_CrossPartyRead(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	victim := newInd("own-victim")
	victim.Attachments[0].ContentData = []byte("victim-secret")
	require.NoError(t, repo.CreateIndividual(ctx, victim))
	victimContentID := victim.Attachments[0].ID

	orphanID := uuid.NewString()
	require.NoError(t, db.Exec("INSERT INTO attachment_contents (id, party_id, data) VALUES (?, ?, ?)",
		orphanID, victim.ID, []byte("orphan-secret")).Error)

	for name, refID := range map[string]string{"live": victimContentID, "orphan": orphanID} {
		t.Run(name+"/create", func(t *testing.T) {
			attacker := newInd("own-attacker-c-" + name)
			attacker.Attachments = []domain.Attachment{{ID: uuid.NewString(), Name: "x", MimeType: "text/plain", RefType: "Internal", RefID: refID}}
			require.NoError(t, repo.CreateIndividual(ctx, attacker))

			got, err := repo.GetIndividual(ctx, attacker.ID)
			require.NoError(t, err)
			require.Len(t, got.Attachments, 1)
			assert.Empty(t, got.Attachments[0].ContentData)
			assert.NotEqual(t, refID, got.Attachments[0].RefID, "a client-supplied refId is not kept")
		})
		t.Run(name+"/update organization", func(t *testing.T) {
			attacker := newOrg("own-attacker-u-" + name)
			attacker.Attachments = nil
			require.NoError(t, repo.CreateOrganization(ctx, attacker))
			attacker.Attachments = []domain.Attachment{{ID: uuid.NewString(), Name: "x", MimeType: "text/plain", RefType: "Internal", RefID: refID}}
			require.NoError(t, repo.UpdateOrganization(ctx, attacker))

			got, err := repo.GetOrganization(ctx, attacker.ID)
			require.NoError(t, err)
			require.Len(t, got.Attachments, 1)
			assert.Empty(t, got.Attachments[0].ContentData)
		})
	}

	got, err := repo.GetIndividual(ctx, victim.ID)
	require.NoError(t, err)
	assert.Equal(t, []byte("victim-secret"), got.Attachments[0].ContentData, "the owner still reads its bytes")
}

// Bytes sent under an id that already holds another party's content must not overwrite it. The
// id is silently replaced: the outcome must not tell a taken id from a free one by an error.
func TestAttachmentContent_CrossPartyOverwrite(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	victim := newInd("ow-victim")
	require.NoError(t, repo.CreateIndividual(ctx, victim))
	orphanID := uuid.NewString()
	require.NoError(t, db.Exec("INSERT INTO attachment_contents (id, party_id, data) VALUES (?, ?, ?)",
		orphanID, victim.ID, []byte("orphan-original")).Error)

	attacker := newInd("ow-attacker")
	attacker.Attachments = []domain.Attachment{{ID: orphanID, Name: "x", MimeType: "text/plain", ContentData: []byte("overwritten")}}
	require.NoError(t, repo.CreateIndividual(ctx, attacker))

	var data []byte
	require.NoError(t, db.Raw("SELECT data FROM attachment_contents WHERE id = ?", orphanID).Row().Scan(&data))
	assert.Equal(t, []byte("orphan-original"), data)

	got, err := repo.GetIndividual(ctx, attacker.ID)
	require.NoError(t, err)
	require.Len(t, got.Attachments, 1)
	assert.NotEqual(t, orphanID, got.Attachments[0].ID, "the taken id was replaced")
	assert.Equal(t, []byte("overwritten"), got.Attachments[0].ContentData, "the attacker keeps its own bytes")
}

// A free client-supplied id is kept; an id of another party's attachment row (S3 or Internal) is
// regenerated instead of failing with a primary-key violation.
func TestAttachmentIDs_ForeignRowRegenerated(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	victim := newInd("ids-victim")
	victim.Attachments = []domain.Attachment{{ID: uuid.NewString(), Name: "s", MimeType: "text/plain", RefType: "S3", RefID: "s3://b/k"}}
	require.NoError(t, repo.CreateIndividual(ctx, victim))
	foreign := victim.Attachments[0].ID
	free := uuid.NewString()

	other := newOrg("ids-other")
	other.Attachments = []domain.Attachment{
		{ID: foreign, Name: "a", MimeType: "text/plain", RefType: "S3", RefID: "s3://b/o"},
		{ID: free, Name: "b", MimeType: "text/plain", RefType: "S3", RefID: "s3://b/p"},
	}
	require.NoError(t, repo.CreateOrganization(ctx, other))

	got, err := repo.GetOrganization(ctx, other.ID)
	require.NoError(t, err)
	ids := []string{}
	for _, a := range got.Attachments {
		ids = append(ids, a.ID)
	}
	assert.Contains(t, ids, free)
	assert.NotContains(t, ids, foreign)
	assert.Len(t, ids, 2)

	still, err := repo.GetIndividual(ctx, victim.ID)
	require.NoError(t, err)
	assert.Equal(t, foreign, still.Attachments[0].ID, "the victim's attachment is untouched")
}

// A concurrent writer can take the id between the lookup and the insert. The caller then gets a
// generic invalid-payload error that does not echo the id.
func TestAttachmentContent_LostRaceIsGeneric(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	repo := NewPartyRepository(f.DB, testKeys, testOutboxRetention)
	ctx := context.Background()

	winner := newInd("race-winner")
	winner.Attachments = nil
	require.NoError(t, NewPartyRepository(db, testKeys, testOutboxRetention).CreateIndividual(ctx, winner))

	contentID := uuid.NewString()
	require.NoError(t, f.Callback().Row().After("gorm:row").Register("race:steal", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "UNION SELECT id FROM attachment_contents") {
			require.NoError(t, db.Exec("INSERT INTO attachment_contents (id, party_id, data) VALUES (?, ?, ?)",
				contentID, winner.ID, []byte("won")).Error)
		}
	}))

	loser := newInd("race-loser")
	loser.Attachments = []domain.Attachment{{ID: contentID, Name: "x", MimeType: "text/plain", ContentData: []byte("lost")}}
	err := repo.CreateIndividual(ctx, loser)

	require.ErrorIs(t, err, domain.ErrInvalidPayload)
	assert.NotContains(t, err.Error(), contentID)
	_, err = repo.GetIndividual(ctx, loser.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "the failed create rolled back")
}

// Content deleted by migration 000013 (or by any other means) leaves a live attachment whose
// ref_id points nowhere. Reads and updates tolerate it: no error, just no bytes.
func TestAttachmentContent_DanglingRefIDIsTolerated(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	ind, org := newInd("dangling-ind"), newOrg("dangling-org")
	require.NoError(t, repo.CreateIndividual(ctx, ind))
	require.NoError(t, repo.CreateOrganization(ctx, org))
	require.NoError(t, db.Exec("DELETE FROM attachment_contents WHERE party_id IN (?, ?)", ind.ID, org.ID).Error)

	gotInd, err := repo.GetIndividual(ctx, ind.ID)
	require.NoError(t, err)
	require.Len(t, gotInd.Attachments, 1)
	assert.Equal(t, "Internal", gotInd.Attachments[0].RefType)
	assert.Empty(t, gotInd.Attachments[0].ContentData)

	gotOrg, err := repo.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, gotOrg.Attachments, 1)
	assert.Empty(t, gotOrg.Attachments[0].ContentData)

	// Re-sending the dangling attachment (as a client round-trip does) succeeds.
	require.NoError(t, repo.UpdateIndividual(ctx, gotInd))
	require.NoError(t, repo.UpdateOrganization(ctx, gotOrg))
	again, err := repo.GetIndividual(ctx, ind.ID)
	require.NoError(t, err)
	require.Len(t, again.Attachments, 1)
	assert.Empty(t, again.Attachments[0].ContentData)
}

// The case migration 000013 mishandled: an Internal attachment whose ref_id differs from its own
// id. When the content is still owned by the party, an update re-sending it without an id keeps
// the bytes.
func TestAttachmentContent_UpdateKeepsContentReferencedByRefID(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	ind := newInd("refid-keep")
	require.NoError(t, repo.CreateIndividual(ctx, ind))
	contentID := ind.Attachments[0].ID

	ind.Attachments = []domain.Attachment{{Name: "a.txt", MimeType: "text/plain", RefType: "Internal", RefID: contentID}}
	require.NoError(t, repo.UpdateIndividual(ctx, ind))

	got, err := repo.GetIndividual(ctx, ind.ID)
	require.NoError(t, err)
	require.Len(t, got.Attachments, 1)
	assert.Equal(t, contentID, got.Attachments[0].RefID)
	assert.NotEqual(t, contentID, got.Attachments[0].ID)
	assert.Equal(t, []byte("payload"), got.Attachments[0].ContentData)
}

// An unchanged re-send (Internal, own id, no bytes) keeps the stored bytes; dropping the
// attachment deletes them.
func TestAttachmentContent_UpdateKeepsAndDeletes(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	ind := newInd("upd-keep")
	require.NoError(t, repo.CreateIndividual(ctx, ind))
	attID := ind.Attachments[0].ID

	ind.Attachments = []domain.Attachment{{ID: attID, Name: "a.txt", MimeType: "text/plain", RefType: "Internal", RefID: attID}}
	require.NoError(t, repo.UpdateIndividual(ctx, ind))
	got, err := repo.GetIndividual(ctx, ind.ID)
	require.NoError(t, err)
	assert.Equal(t, []byte("payload"), got.Attachments[0].ContentData)
	assert.Equal(t, int64(1), contentRows(t, ind.ID))

	ind.Attachments = nil
	require.NoError(t, repo.UpdateIndividual(ctx, ind))
	assert.Equal(t, int64(0), contentRows(t, ind.ID), "removed attachment's bytes are deleted")

	org := newOrg("upd-keep-org")
	require.NoError(t, repo.CreateOrganization(ctx, org))
	org.Attachments = nil
	require.NoError(t, repo.UpdateOrganization(ctx, org))
	assert.Equal(t, int64(0), contentRows(t, org.ID))
}

func TestAttachmentContent_DeletedWithParty(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	ind, org := newInd("del-ind"), newOrg("del-org")
	require.NoError(t, repo.CreateIndividual(ctx, ind))
	require.NoError(t, repo.CreateOrganization(ctx, org))
	require.Equal(t, int64(1), contentRows(t, ind.ID))
	require.Equal(t, int64(1), contentRows(t, org.ID))

	require.NoError(t, repo.DeleteParty(ctx, ind.ID))
	require.NoError(t, repo.DeleteParty(ctx, org.ID))
	assert.Equal(t, int64(0), contentRows(t, ind.ID))
	assert.Equal(t, int64(0), contentRows(t, org.ID))
}

func TestGetOrganization_LoadsAttachmentBytes(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	org := newOrg("getorg-bytes")
	require.NoError(t, repo.CreateOrganization(ctx, org))

	got, err := repo.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, got.Attachments, 1)
	assert.Equal(t, []byte("payload"), got.Attachments[0].ContentData)
}
