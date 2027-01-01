package rabbitmq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/party-management/internal/domain"
)

func TestClassifyError(t *testing.T) {
	pgDup := &pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint \"uq_individual_email\""}
	cases := []struct {
		name         string
		err          error
		code, status string
	}{
		{"not found", fmt.Errorf("failed to get party: %w", domain.ErrNotFound), CodeNotFound, "party not found"},
		{"invalid type", fmt.Errorf("%w: abc", domain.ErrInvalidType), CodeInvalidInput, "invalid party type"},
		{"invalid payload", fmt.Errorf("%w: missing individual payload", domain.ErrInvalidPayload), CodeInvalidInput, "invalid payload"},
		{"id required", domain.ErrIDRequired, CodeInvalidInput, "party id is required"},
		{"pg unique violation", fmt.Errorf("failed to create individual: %w", pgDup), CodeAlreadyExists, msgAlreadyExists},
		{"gorm duplicated key", fmt.Errorf("x: %w", gorm.ErrDuplicatedKey), CodeAlreadyExists, msgAlreadyExists},
		{"pg foreign key violation", fmt.Errorf("x: %w", &pgconn.PgError{Code: "23503", Message: "violates foreign key constraint fk_x"}), CodeConflict, msgReferenced},
		{"other pg error", &pgconn.PgError{Code: "08006", Message: "connection failure"}, CodeInternal, msgInternal},
		{"unauthenticated", errMissingAuthorization, "", "missing Authorization header"},
		{"unknown", errors.New("dial tcp 10.0.0.1:5432: connection refused"), CodeInternal, msgInternal},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, msg := classifyError(c.err)
			assert.Equal(t, c.code, code)
			assert.Equal(t, c.status, msg)
			assert.NotContains(t, msg, "constraint")
			assert.NotContains(t, msg, "10.0.0.1")
		})
	}
}

func TestErrorReply_Body(t *testing.T) {
	assert.Equal(t, map[string]string{"error": "party not found", "code": CodeNotFound}, errorReply(domain.ErrNotFound))
	assert.Equal(t, map[string]string{"error": "missing Authorization header"}, errorReply(errMissingAuthorization))
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestListener_HandleCommand_RawDatabaseErrorIsNotLeaked(t *testing.T) {
	logs := captureLogs(t)
	h, repo, _ := setupHandlerWithMocks()
	repo.On("CreateIndividual", testifymock.Anything, testifymock.Anything).
		Return(fmt.Errorf("failed to create individual: %w", &pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint \"uq_individual_email\""}))
	// The create is id-less, so its id is derived: no row under it means the violation is the
	// email index, not a redelivery, and the conflict is replied.
	repo.On("GetIndividual", testifymock.Anything, testifymock.Anything).Return(nil, domain.ErrNotFound)
	acker := &fakeAcker{}
	pub := &fakeReplyPublisher{}

	(&Listener{}).handleCommand(context.Background(), pub, h, amqp.Delivery{
		Acknowledger: acker, RoutingKey: CmdPartyCreate,
		Headers:       authedHeaders(),
		Body:          []byte(`{"@type":"Individual","givenName":"A","individual":{"id":"p1","givenName":"A"}}`),
		ReplyTo:       "reply.q",
		CorrelationId: "corr-dup",
	})

	require.Len(t, pub.published, 1)
	var body map[string]string
	require.NoError(t, json.Unmarshal(pub.published[0].msg.Body, &body))
	assert.Equal(t, CodeAlreadyExists, body["code"])
	assert.Equal(t, msgAlreadyExists, body["error"])
	assert.NotContains(t, string(pub.published[0].msg.Body), "constraint")
	assert.Contains(t, logs.String(), "uq_individual_email", "the raw error is logged server-side")
	assert.Contains(t, logs.String(), "corr-dup", "with the correlation id")
}

func TestListener_HandleCommand_MalformedJSONIsInvalidPayload(t *testing.T) {
	logs := captureLogs(t)
	h, _, _ := setupHandlerWithMocks()
	pub := &fakeReplyPublisher{}
	(&Listener{}).handleCommand(context.Background(), pub, h, amqp.Delivery{
		Acknowledger: &fakeAcker{}, RoutingKey: CmdPartyPatch, Headers: authedHeaders(),
		Body: []byte(`{bad`), ReplyTo: "reply.q", CorrelationId: "c1",
	})
	require.Len(t, pub.published, 1)
	assert.JSONEq(t, `{"error":"`+msgInvalidPayload+`","code":"INVALID_INPUT"}`, string(pub.published[0].msg.Body))
	assert.Contains(t, logs.String(), "unmarshal")
}

func replyBody(t *testing.T, pub *mockTestPublisher) map[string]string {
	t.Helper()
	for _, c := range pub.Calls {
		if c.Method == "Publish" && c.Arguments.String(2) == "reply-queue" {
			return c.Arguments.Get(3).(map[string]string)
		}
	}
	t.Fatal("no reply published")
	return nil
}

func TestHandlers_InlineErrorReplies_AreSafe(t *testing.T) {
	logs := captureLogs(t)
	raw := fmt.Errorf("db: %w", &pgconn.PgError{Code: "08006", Message: "connection failure to 10.0.0.1"})
	ctx := context.Background()
	d := func(body string) amqp.Delivery {
		return amqp.Delivery{Body: []byte(body), ReplyTo: "reply-queue", CorrelationId: "corr-x"}
	}
	cases := []struct {
		name  string
		setup func(*MockRepository)
		run   func(*Handlers) error
		want  map[string]string
	}{
		{"get not found", func(r *MockRepository) { r.On("GetParty", ctx, "p").Return(nil, domain.ErrNotFound) },
			func(h *Handlers) error { return h.HandleGetParty(ctx, d(`{"id":"p"}`)) },
			map[string]string{"error": "party not found", "code": CodeNotFound}},
		{"get id required", func(*MockRepository) {},
			func(h *Handlers) error { return h.HandleGetParty(ctx, d(`{}`)) },
			map[string]string{"error": "party id is required", "code": CodeInvalidInput}},
		{"get db error", func(r *MockRepository) { r.On("GetParty", ctx, "p").Return(nil, raw) },
			func(h *Handlers) error { return h.HandleGetParty(ctx, d(`{"id":"p"}`)) },
			map[string]string{"error": msgInternal, "code": CodeInternal}},
		{"search db error", func(r *MockRepository) { r.On("SearchParties", ctx, testifymock.Anything).Return(nil, raw) },
			func(h *Handlers) error { return h.HandleSearchParty(ctx, d(`{}`)) },
			map[string]string{"error": msgInternal, "code": CodeInternal}},
		{"purge not found", func(r *MockRepository) {
			r.On("GetParty", ctx, "p").Return(nil, domain.ErrNotFound)
			r.On("ErasePerson", ctx, "p", testifymock.Anything).Return(nil, domain.ErrNotFound)
		},
			func(h *Handlers) error { return h.HandlePurgeParty(ctx, d(`{"id":"p"}`)) },
			map[string]string{"error": "party not found", "code": CodeNotFound}},
		{"purge db error", func(r *MockRepository) {
			r.On("GetParty", ctx, "p").Return(&domain.Party{ID: "p", Status: string(domain.PartyStatusDeleted)}, nil)
			r.On("ErasePerson", ctx, "p", testifymock.Anything).Return(nil, raw)
		},
			func(h *Handlers) error { return h.HandlePurgeParty(ctx, d(`{"id":"p"}`)) },
			map[string]string{"error": msgInternal, "code": CodeInternal}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, repo, pub := setupHandlerWithMocks()
			c.setup(repo)
			pub.On("Publish", testifymock.Anything, "", "reply-queue", testifymock.Anything).Return(nil)
			require.NoError(t, c.run(h))
			assert.Equal(t, c.want, replyBody(t, pub))
		})
	}
	assert.Contains(t, logs.String(), "10.0.0.1", "raw detail is logged")
	assert.Contains(t, logs.String(), "corr-x")
}

func TestClassifyError_InvalidAttachmentURL(t *testing.T) {
	code, msg := classifyError(fmt.Errorf("x: %w", domain.ErrInvalidAttachmentURL))
	assert.Equal(t, CodeInvalidInput, code)
	assert.Equal(t, domain.ErrInvalidAttachmentURL.Error(), msg)
}

func TestClassifyError_InvalidAttachmentRef(t *testing.T) {
	code, msg := classifyError(fmt.Errorf("x: %w", domain.ErrInvalidAttachmentRef))
	assert.Equal(t, CodeInvalidInput, code)
	assert.Equal(t, domain.ErrInvalidAttachmentRef.Error(), msg)
}

func TestClassifyError_AttachmentSourceRules(t *testing.T) {
	for _, sentinel := range []error{domain.ErrAttachmentSourceRequired, domain.ErrAttachmentURLOnStored} {
		code, msg := classifyError(fmt.Errorf("x: %w", sentinel))
		assert.Equal(t, CodeInvalidInput, code)
		assert.Equal(t, sentinel.Error(), msg)
	}
}

// A status change the erasure saga owns is a conflict (409 at the BFF); an unknown status value is
// invalid input (422).
func TestClassifyError_StatusGuard(t *testing.T) {
	code, msg := classifyError(fmt.Errorf("x: %w", domain.ErrStatusTransition))
	assert.Equal(t, CodeConflict, code)
	assert.Equal(t, domain.ErrStatusTransition.Error(), msg)

	code, msg = classifyError(fmt.Errorf("x: %w", domain.ErrInvalidStatus))
	assert.Equal(t, CodeInvalidInput, code)
	assert.Equal(t, domain.ErrInvalidStatus.Error(), msg)
}
