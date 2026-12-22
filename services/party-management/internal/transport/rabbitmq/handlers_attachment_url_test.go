package rabbitmq

import (
	"context"
	"encoding/json"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"

	"tmf/services/party-management/internal/domain"
)

func TestValidateAttachmentURLs(t *testing.T) {
	assert.NoError(t, validateAttachments(nil))
	assert.NoError(t, validateAttachments([]AttachmentDTO{{URL: "https://example.com/a.pdf"}, {Name: "internal"}}))
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{URL: "https://example.com/a.pdf"}, {URL: "javascript:alert(1)"}}), domain.ErrInvalidAttachmentURL)
	// refType S3 with a javascript: refId passes the url check (no url) but not the ref check.
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{RefType: "S3", RefID: "javascript:alert(1)"}}), domain.ErrInvalidAttachmentRef)
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{RefType: "Nope"}}), domain.ErrInvalidAttachmentRef)
	assert.NoError(t, validateAttachments([]AttachmentDTO{{RefType: "S3", RefID: "s3://bucket/key"}}))
}

// An unsafe attachment url is rejected on create and update, for both party types,
// before anything is persisted or published.
func TestHandlers_RejectUnsafeAttachmentURL(t *testing.T) {
	evil := []map[string]any{{"name": "x", "url": "javascript:alert(1)"}}
	for _, typ := range []string{"Individual", "Organization"} {
		t.Run("create "+typ, func(t *testing.T) {
			h, repo, pub := setupHandlerWithMocks()
			body, _ := json.Marshal(map[string]any{"@type": typ, "id": "p-1", "attachments": evil})
			err := h.HandleCreateParty(context.Background(), amqp.Delivery{Body: body})
			assert.ErrorIs(t, err, domain.ErrInvalidAttachmentURL)
			repo.AssertNotCalled(t, "CreateIndividual", testifymock.Anything, testifymock.Anything)
			repo.AssertNotCalled(t, "CreateOrganization", testifymock.Anything, testifymock.Anything)
			pub.AssertNotCalled(t, "Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything)
		})
		t.Run("update "+typ, func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, "p-1").Return(&domain.Party{ID: "p-1", Type: domain.PartyType(typ)}, nil)
			body, _ := json.Marshal(map[string]any{"@type": typ, "id": "p-1", "attachments": evil})
			err := h.HandleUpdateParty(ctx, amqp.Delivery{Body: body})
			assert.ErrorIs(t, err, domain.ErrInvalidAttachmentURL)
		})
	}
}
