package postgres

import (
	"context"
	"testing"
	"tmf/services/party-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression: re-sending an attachment's bytes that are already stored used to fail with a
// duplicate key error on attachment_contents_pkey.
func TestUpdate_ResendingStoredAttachmentContent(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	t.Run("individual", func(t *testing.T) {
		ind := newInd("resend-ind")
		require.NoError(t, repo.CreateIndividual(ctx, ind))

		ind.GivenName = "Changed"
		require.NoError(t, repo.UpdateIndividual(ctx, ind))
		ind.Attachments[0].ContentData = []byte("new-payload")
		require.NoError(t, repo.UpdateIndividual(ctx, ind), "an unchanged re-send and a changed re-send both succeed")

		got, err := repo.GetIndividual(ctx, ind.ID)
		require.NoError(t, err)
		assert.Equal(t, "Changed", got.GivenName)
		require.Len(t, got.Attachments, 1)
		assert.Equal(t, []byte("new-payload"), got.Attachments[0].ContentData)
	})

	t.Run("organization", func(t *testing.T) {
		org := newOrg("resend-org")
		require.NoError(t, repo.CreateOrganization(ctx, org))

		org.TradingName = "Changed"
		require.NoError(t, repo.UpdateOrganization(ctx, org))

		// GetOrganization does not load the bytes, so read the stored row.
		var stored attachmentContentModel
		require.NoError(t, db.First(&stored, "id = ?", org.Attachments[0].ID).Error)
		assert.Equal(t, []byte("payload"), stored.Data)
	})
}

// Generated ids of every child row are written back to the domain value, as attachments' are.
func TestCreate_WritesGeneratedChildIDsBack(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	ind := newInd("genid-ind")
	clearChildIDs(&ind.Party)
	require.NoError(t, repo.CreateIndividual(ctx, ind))

	got, err := repo.GetIndividual(ctx, ind.ID)
	require.NoError(t, err)
	assertChildIDsMatch(t, ind.Party, got.Party)

	ind.GivenName = "Changed"
	clearChildIDs(&ind.Party)
	require.NoError(t, repo.UpdateIndividual(ctx, ind))
	got, err = repo.GetIndividual(ctx, ind.ID)
	require.NoError(t, err)
	assertChildIDsMatch(t, ind.Party, got.Party)
}

func clearChildIDs(p *domain.Party) {
	for i := range p.ContactMediums {
		p.ContactMediums[i].ID = ""
	}
	for i := range p.Identifications {
		p.Identifications[i].ID = ""
	}
	for i := range p.RelatedParties {
		p.RelatedParties[i].ID = ""
	}
	for i := range p.Characteristics {
		p.Characteristics[i].ID = ""
	}
	for i := range p.ExternalReferences {
		p.ExternalReferences[i].ID = ""
	}
	for i := range p.TaxExemptions {
		p.TaxExemptions[i].ID = ""
	}
	for i := range p.Attachments {
		p.Attachments[i].ID = ""
	}
}

func childIDs(p domain.Party) map[string][]string {
	ids := map[string][]string{}
	for _, c := range p.ContactMediums {
		ids["contactMediums"] = append(ids["contactMediums"], c.ID)
	}
	for _, c := range p.Identifications {
		ids["identifications"] = append(ids["identifications"], c.ID)
	}
	for _, c := range p.RelatedParties {
		ids["relatedParties"] = append(ids["relatedParties"], c.ID)
	}
	for _, c := range p.Characteristics {
		ids["characteristics"] = append(ids["characteristics"], c.ID)
	}
	for _, c := range p.ExternalReferences {
		ids["externalReferences"] = append(ids["externalReferences"], c.ID)
	}
	for _, c := range p.TaxExemptions {
		ids["taxExemptions"] = append(ids["taxExemptions"], c.ID)
	}
	for _, c := range p.Attachments {
		ids["attachments"] = append(ids["attachments"], c.ID)
	}
	return ids
}

// assertChildIDsMatch requires every child collection to be non-empty, every id to be set on the
// written value, and the ids to equal the stored ones.
func assertChildIDsMatch(t *testing.T, written, stored domain.Party) {
	t.Helper()
	w, s := childIDs(written), childIDs(stored)
	require.Len(t, w, 7, "the fixture has every child collection")
	for name, ids := range w {
		for _, id := range ids {
			assert.NotEmpty(t, id, name)
		}
		assert.ElementsMatch(t, ids, s[name], name)
	}
}
