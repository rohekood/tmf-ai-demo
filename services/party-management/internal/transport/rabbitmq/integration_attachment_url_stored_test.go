package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	amqp091 "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/party-management/internal/domain"
)

// The url-attachment edit rules against real Postgres: a stored attachment is resent as the API
// returned it (unchanged or renamed) and succeeds, a url on its id is rejected, and a new
// attachment with no source is rejected. The party id is unique per run so -count>1 never
// collides with rows an earlier run left behind.
func TestIntegration_UpdateParty_UrlAttachmentStoredRules(t *testing.T) {
	suite := setupTestSuite(t)
	ctx := context.Background()
	id := "int-url-stored-" + uuid.NewString()
	const link = "https://example.com/files/contract.pdf"

	// Registered before the create so a failed create still cleans up: a missing party is fine,
	// any other error or a row left behind is reported.
	t.Cleanup(func() {
		if err := suite.Repo.DeleteParty(context.Background(), id); err != nil && !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("cleanup: delete party %s: %v", id, err)
			return
		}
		var n int64
		if err := suite.DB.Table("parties").Where("id = ?", id).Count(&n).Error; err != nil || n != 0 {
			t.Errorf("cleanup: party %s still present (count=%d, err=%v)", id, n, err)
		}
	})

	create, _ := json.Marshal(map[string]any{
		"@type": "Individual", "id": id, "givenName": "Url", "familyName": "Stored",
		"attachments": []map[string]any{{"name": "contract.pdf", "mimeType": "application/pdf", "attachmentType": "Document", "url": link}},
	})
	require.NoError(t, suite.Handlers.HandleCreateParty(ctx, amqp091.Delivery{Body: create}))

	created, err := suite.Repo.GetParty(ctx, id)
	require.NoError(t, err)
	require.Len(t, created.Attachments, 1)
	stored := created.Attachments[0]
	assert.Equal(t, link, stored.RefID)

	update := func(atts ...map[string]any) error {
		body, _ := json.Marshal(map[string]any{
			"@type": "Individual", "id": id, "givenName": "Url", "familyName": "Stored", "attachments": atts,
		})
		return suite.Handlers.HandleUpdateParty(ctx, amqp091.Delivery{Body: body})
	}
	echo := func(name string) map[string]any {
		return map[string]any{
			"id": stored.ID, "name": name, "mimeType": stored.MimeType, "attachmentType": stored.AttachmentType,
			"refType": stored.RefType, "refId": stored.RefID,
		}
	}
	reload := func() domain.Attachment {
		p, err := suite.Repo.GetParty(ctx, id)
		require.NoError(t, err)
		require.Len(t, p.Attachments, 1)
		return p.Attachments[0]
	}

	// Resent unchanged.
	require.NoError(t, update(echo("contract.pdf")))
	got := reload()
	assert.Equal(t, stored.ID, got.ID)
	assert.Equal(t, "contract.pdf", got.Name)
	assert.Equal(t, link, got.RefID)

	// Resent renamed: succeeds and the rename is persisted, the reference is untouched.
	require.NoError(t, update(echo("renamed.pdf")))
	got = reload()
	assert.Equal(t, stored.ID, got.ID)
	assert.Equal(t, "renamed.pdf", got.Name)
	assert.Equal(t, link, got.RefID)

	// A url on the stored id is rejected and nothing changes.
	withURL := echo("renamed.pdf")
	withURL["url"] = "https://example.com/other.pdf"
	assert.ErrorIs(t, update(withURL), domain.ErrAttachmentURLOnStored)
	got = reload()
	assert.Equal(t, link, got.RefID)

	// A new attachment with no url, content or refId is rejected.
	assert.ErrorIs(t, update(echo("renamed.pdf"), map[string]any{"name": "empty", "attachmentType": "Document"}), domain.ErrAttachmentSourceRequired)
	reload()
}
