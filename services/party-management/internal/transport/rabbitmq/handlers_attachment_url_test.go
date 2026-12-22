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
	assert.NoError(t, validateAttachments(nil, nil))
	assert.NoError(t, validateAttachments([]AttachmentDTO{{URL: "https://example.com/a.pdf"}, {Name: "uploaded", Content: []byte("x")}}, nil))
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{URL: "https://example.com/a.pdf"}, {URL: "javascript:alert(1)"}}, nil), domain.ErrInvalidAttachmentURL)
	// refType S3 with a javascript: refId passes the url check (no url) but not the ref check.
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{RefType: "S3", RefID: "javascript:alert(1)"}}, nil), domain.ErrInvalidAttachmentRef)
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{RefType: "Nope"}}, nil), domain.ErrInvalidAttachmentRef)
	assert.NoError(t, validateAttachments([]AttachmentDTO{{RefType: "S3", RefID: "s3://bucket/key"}}, nil))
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

// An edit that resends the stored attachments (as the UI edit form does) succeeds even when a
// stored attachment is a legacy value that would be rejected today; a changed or new unsafe
// attachment is still rejected.
func TestValidateAttachments_EchoedStoredAttachment(t *testing.T) {
	stored := []domain.Attachment{
		{ID: "a1", Name: "old", MimeType: "text/plain", AttachmentType: "Doc", RefType: "S3", RefID: "javascript:alert(1)"},
		{ID: "a2", Name: "spaced", RefType: "Weird", RefID: "has space"},
	}
	echo := func(i int) AttachmentDTO {
		a := stored[i]
		return AttachmentDTO{ID: a.ID, Name: a.Name, MimeType: a.MimeType, AttachmentType: a.AttachmentType, RefType: a.RefType, RefID: a.RefID}
	}
	assert.NoError(t, validateAttachments([]AttachmentDTO{echo(0), echo(1)}, stored))
	// Without the stored attachments the same payload is rejected (create).
	assert.Error(t, validateAttachments([]AttachmentDTO{echo(0)}, nil))

	changed := func(f func(*AttachmentDTO)) error {
		d := echo(0)
		f(&d)
		return validateAttachments([]AttachmentDTO{d}, stored)
	}
	assert.Error(t, changed(func(d *AttachmentDTO) { d.RefID = "javascript:alert(2)" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.Name = "renamed" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.MimeType = "x/y" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.AttachmentType = "Other" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.RefType = "Internal" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.ID = "" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.ID = "other" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.URL = "javascript:alert(1)" }))
	assert.Error(t, changed(func(d *AttachmentDTO) { d.Content = []byte("x") }))
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{echo(0), {Name: "new", URL: "data:text/html,x"}}, stored), domain.ErrInvalidAttachmentURL)
}

// HandleUpdateParty accepts an echoed legacy attachment and still rejects a changed one.
func TestHandleUpdateParty_EchoedLegacyAttachment(t *testing.T) {
	legacy := domain.Attachment{ID: "a1", Name: "old", RefType: "S3", RefID: "javascript:alert(1)"}
	echo := map[string]any{"id": "a1", "name": "old", "refType": "S3", "refId": "javascript:alert(1)"}
	changed := map[string]any{"id": "a1", "name": "old", "refType": "S3", "refId": "javascript:alert(2)"}
	for _, typ := range []string{"Individual", "Organization"} {
		run := func(att map[string]any) (*MockRepository, error) {
			h, repo, pub := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, "p-1").Return(&domain.Party{ID: "p-1", Type: domain.PartyType(typ), Status: "Initialized", Attachments: []domain.Attachment{legacy}}, nil)
			repo.On("UpdateIndividual", ctx, testifymock.Anything).Return(nil).Maybe()
			repo.On("UpdateOrganization", ctx, testifymock.Anything).Return(nil).Maybe()
			pub.On("Publish", ctx, testifymock.Anything, testifymock.Anything, testifymock.Anything).Return(nil).Maybe()
			body, _ := json.Marshal(map[string]any{"@type": typ, "id": "p-1", "attachments": []map[string]any{att}})
			return repo, h.HandleUpdateParty(ctx, amqp.Delivery{Body: body})
		}
		t.Run("echo "+typ, func(t *testing.T) {
			_, err := run(echo)
			assert.NoError(t, err)
		})
		t.Run("changed "+typ, func(t *testing.T) {
			repo, err := run(changed)
			assert.ErrorIs(t, err, domain.ErrInvalidAttachmentRef)
			repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
			repo.AssertNotCalled(t, "UpdateOrganization", testifymock.Anything, testifymock.Anything)
		})
	}
}

// A new attachment needs a url, content or a refId: without one the server would store an
// Internal attachment with an empty refId that points at nothing.
func TestValidateAttachments_NewAttachmentNeedsSource(t *testing.T) {
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{Name: "empty"}}, nil), domain.ErrAttachmentSourceRequired)
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{Name: "empty", RefType: "Internal"}}, nil), domain.ErrAttachmentSourceRequired)
	assert.NoError(t, validateAttachments([]AttachmentDTO{{URL: "https://example.com/a.pdf"}}, nil))
	assert.NoError(t, validateAttachments([]AttachmentDTO{{Content: []byte("x")}}, nil))
	assert.NoError(t, validateAttachments([]AttachmentDTO{{RefType: "S3", RefID: "bucket/key"}}, nil))

	// An id the party does not store is a new attachment too.
	stored := []domain.Attachment{{ID: "a1", Name: "n", RefType: "Internal", RefID: ""}}
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{{ID: "other", Name: "n"}}, stored), domain.ErrAttachmentSourceRequired)
}

// A url on an attachment that is already stored is rejected (its reference is never rewritten);
// the unchanged echo and an edit of its other fields still pass, even for a legacy empty refId.
func TestValidateAttachments_URLOnStoredAttachment(t *testing.T) {
	stored := []domain.Attachment{{ID: "a1", Name: "n", MimeType: "text/plain", AttachmentType: "Doc", RefType: "Internal", RefID: ""}}
	echo := AttachmentDTO{ID: "a1", Name: "n", MimeType: "text/plain", AttachmentType: "Doc", RefType: "Internal"}
	assert.NoError(t, validateAttachments([]AttachmentDTO{echo}, stored))

	renamed := echo
	renamed.Name = "renamed"
	assert.NoError(t, validateAttachments([]AttachmentDTO{renamed}, stored))

	withURL := echo
	withURL.URL = "https://example.com/a.pdf"
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{withURL}, stored), domain.ErrAttachmentURLOnStored)
	withURL.RefType, withURL.RefID = "S3", "bucket/key"
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{withURL}, stored), domain.ErrAttachmentURLOnStored)
	// An invalid url is still reported as an invalid url.
	withURL.URL = "javascript:alert(1)"
	assert.ErrorIs(t, validateAttachments([]AttachmentDTO{withURL}, stored), domain.ErrInvalidAttachmentURL)
}

// Both rules reach the caller on create and update, before anything is persisted.
func TestHandlers_RejectAttachmentWithoutSourceOrURLOnStored(t *testing.T) {
	for _, typ := range []string{"Individual", "Organization"} {
		t.Run("create without source "+typ, func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			body, _ := json.Marshal(map[string]any{"@type": typ, "id": "p-1", "attachments": []map[string]any{{"name": "x"}}})
			err := h.HandleCreateParty(context.Background(), amqp.Delivery{Body: body})
			assert.ErrorIs(t, err, domain.ErrAttachmentSourceRequired)
			repo.AssertNotCalled(t, "CreateIndividual", testifymock.Anything, testifymock.Anything)
			repo.AssertNotCalled(t, "CreateOrganization", testifymock.Anything, testifymock.Anything)
		})
		t.Run("update url on stored "+typ, func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			ctx := context.Background()
			stored := domain.Attachment{ID: "a1", Name: "n", RefType: "S3", RefID: "bucket/key"}
			repo.On("GetParty", ctx, "p-1").Return(&domain.Party{ID: "p-1", Type: domain.PartyType(typ), Attachments: []domain.Attachment{stored}}, nil)
			att := map[string]any{"id": "a1", "name": "n", "refType": "S3", "refId": "bucket/key", "url": "https://example.com/new.pdf"}
			body, _ := json.Marshal(map[string]any{"@type": typ, "id": "p-1", "attachments": []map[string]any{att}})
			err := h.HandleUpdateParty(ctx, amqp.Delivery{Body: body})
			assert.ErrorIs(t, err, domain.ErrAttachmentURLOnStored)
			repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
			repo.AssertNotCalled(t, "UpdateOrganization", testifymock.Anything, testifymock.Anything)
		})
	}
}
