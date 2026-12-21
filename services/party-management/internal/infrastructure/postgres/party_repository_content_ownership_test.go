package postgres

import (
	"context"
	"testing"
	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	repo := NewPartyRepository(db)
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

// Bytes sent under an id that already holds another party's content must not overwrite it.
func TestAttachmentContent_CrossPartyOverwrite(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db)
	ctx := context.Background()

	victim := newInd("ow-victim")
	require.NoError(t, repo.CreateIndividual(ctx, victim))
	orphanID := uuid.NewString()
	require.NoError(t, db.Exec("INSERT INTO attachment_contents (id, party_id, data) VALUES (?, ?, ?)",
		orphanID, victim.ID, []byte("orphan-original")).Error)

	attacker := newInd("ow-attacker")
	attacker.Attachments = []domain.Attachment{{ID: orphanID, Name: "x", MimeType: "text/plain", ContentData: []byte("overwritten")}}
	err := repo.CreateIndividual(ctx, attacker)
	require.Error(t, err)

	var data []byte
	require.NoError(t, db.Raw("SELECT data FROM attachment_contents WHERE id = ?", orphanID).Row().Scan(&data))
	assert.Equal(t, []byte("orphan-original"), data)
	_, err = repo.GetIndividual(ctx, attacker.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "the failed create rolled back")
}

// An unchanged re-send (Internal, own id, no bytes) keeps the stored bytes; dropping the
// attachment deletes them.
func TestAttachmentContent_UpdateKeepsAndDeletes(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db)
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
	repo := NewPartyRepository(db)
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
	repo := NewPartyRepository(db)
	ctx := context.Background()

	org := newOrg("getorg-bytes")
	require.NoError(t, repo.CreateOrganization(ctx, org))

	got, err := repo.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	require.Len(t, got.Attachments, 1)
	assert.Equal(t, []byte("payload"), got.Attachments[0].ContentData)
}
