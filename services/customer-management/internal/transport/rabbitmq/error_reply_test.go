package rabbitmq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"
)

func TestClassifyError(t *testing.T) {
	dup := &pgconn.PgError{Code: "23505", Message: "duplicate key value violates unique constraint \"customers_pkey\""}
	cases := []struct {
		name, code, msg string
		err             error
	}{
		{"not found", CodeNotFound, "customer not found", fmt.Errorf("x: %w", domain.ErrNotFound)},
		{"invalid type", CodeInvalidInput, "invalid type", domain.ErrInvalidType},
		{"invalid payload", CodeInvalidInput, "invalid payload", fmt.Errorf("%w: y", domain.ErrInvalidPayload)},
		{"id required", CodeInvalidInput, "id is required", domain.ErrIDRequired},
		{"party deleted", CodeInvalidInput, "the party has been deleted and cannot be used for onboarding", fmt.Errorf("party p1: %w", domain.ErrPartyDeleted)},
		{"party pending", CodeInvalidInput, "the party is pending deletion and cannot be used for onboarding", fmt.Errorf("party p1: %w", domain.ErrPartyDeletionPending)},
		{"party missing", CodeInvalidInput, "the party was not found", fmt.Errorf("party p1: %w", domain.ErrPartyNotFound)},
		{"unique", CodeAlreadyExists, msgAlreadyExists, fmt.Errorf("failed to create customer: %w", dup)},
		{"gorm dup", CodeAlreadyExists, msgAlreadyExists, gorm.ErrDuplicatedKey},
		{"bad json", CodeInvalidInput, "invalid payload", fmt.Errorf("failed to unmarshal payload: %w", &json.SyntaxError{})},
		{"auth", "", "missing Authorization header", errMissingAuthorization},
		{"other", CodeInternal, "internal error", errors.New("party lookup failed: dial tcp 10.1.1.1: refused")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, msg := classifyError(c.err)
			assert.Equal(t, c.code, code)
			assert.Equal(t, c.msg, msg)
		})
	}
	assert.Equal(t, map[string]string{"error": "missing Authorization header"}, errorReply(errMissingAuthorization))
	assert.Equal(t, map[string]string{"error": "customer not found", "code": CodeNotFound}, errorReply(domain.ErrNotFound))
}

func TestHandleOnboardCustomer_PartyCheckErrorIsSafe(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	for name, tc := range map[string]struct {
		err  error
		want map[string]string
	}{
		"deleted": {fmt.Errorf("party p1: %w", domain.ErrPartyDeleted),
			map[string]string{"error": "the party has been deleted and cannot be used for onboarding", "code": CodeInvalidInput}},
		"rpc failure": {errors.New("party lookup failed: amqp: dial tcp 10.1.1.1:5672: refused"),
			map[string]string{"error": "internal error", "code": CodeInternal}},
	} {
		t.Run(name, func(t *testing.T) {
			pub := new(MockPublisher)
			h := NewHandlers(new(MockRepository), pub, nil, nil)
			h.WithPartyChecker(&mockPartyChecker{err: tc.err})
			pub.On("Publish", mock.Anything, "", "reply.q", tc.want).Return(nil).Once()

			d := amqp.Delivery{Body: []byte(`{"id":"c1","name":"T","partyId":"p1","partyType":"Individual"}`), ReplyTo: "reply.q", CorrelationId: "corr-5"}
			require.NoError(t, h.HandleOnboardCustomer(context.Background(), d))
			pub.AssertExpectations(t)
		})
	}
	assert.Contains(t, logs.String(), "10.1.1.1", "raw error logged server-side")
	assert.Contains(t, logs.String(), "corr-5")
}

func TestRPCHandler_ReplyError_IsSafe(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	repo := new(MockRepository)
	pub := new(MockPublisher)
	h := NewRPCHandler(repo, pub, logger)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "q")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-8")

	repo.On("GetCustomer", mock.Anything, "c").Return(nil, errors.New("pq: relation \"customers\" does not exist")).Once()
	pub.On("PublishToQueue", mock.Anything, "q", "corr-8", map[string]string{"error": "internal error", "code": CodeInternal}).Return(nil).Once()
	require.NoError(t, h.HandleGetCustomer(ctx, []byte(`{"customerId":"c"}`)))
	pub.AssertExpectations(t)
	assert.Contains(t, logs.String(), "relation")
}

// An unknown customer is an expected NOT_FOUND reply: it is logged at Info (both lines), never
// at Error; a real fault still logs at Error.
func TestGetCustomer_NotFoundIsNotLoggedAsError(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		wantLevel string
		notLevel  string
	}{
		"unknown customer": {fmt.Errorf("customer c: %w", domain.ErrNotFound), "level=INFO", "level=ERROR"},
		"database fault":   {errors.New("pq: connection refused"), "level=ERROR", "level=WARN"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			h := slog.New(slog.NewTextHandler(&logs, nil))
			prev := slog.Default()
			slog.SetDefault(h)
			defer slog.SetDefault(prev)

			repo := new(MockRepository)
			pub := new(MockPublisher)
			rh := NewRPCHandler(repo, pub, h)
			ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "q")
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-9")
			repo.On("GetCustomer", mock.Anything, "c").Return(nil, tc.err).Once()
			pub.On("PublishToQueue", mock.Anything, "q", "corr-9", mock.Anything).Return(nil).Once()
			require.NoError(t, rh.HandleGetCustomer(ctx, []byte(`{"customerId":"c"}`)))

			out := logs.String()
			assert.Contains(t, out, `msg="Failed to get customer"`)
			assert.Contains(t, out, `msg="rpc request failed"`)
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if strings.Contains(line, "Failed to get customer") || strings.Contains(line, "rpc request failed") {
					assert.Contains(t, line, tc.wantLevel)
					assert.NotContains(t, line, tc.notLevel)
				}
			}
		})
	}
}

// Only the read path treats an unknown customer as an expected answer (Info). A not-found
// reaching any other handler's reply (onboarding, a future patch or delete) stays at Error,
// so an unexpected missing record there is not hidden from dashboards.
func TestLogAndReply_NotFoundLevelDependsOnTheHandlerKind(t *testing.T) {
	notFound := fmt.Errorf("customer c: %w", domain.ErrNotFound)
	for name, tc := range map[string]struct {
		reply func(context.Context, string, error) map[string]string
		level string
	}{
		"read":      {logAndReplyRead, "level=INFO"},
		"non-read":  {logAndReply, "level=ERROR"},
		"read-fail": {logAndReplyRead, "level=ERROR"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)

			err := notFound
			if name == "read-fail" {
				err = errors.New("pq: connection refused")
			}
			got := tc.reply(context.Background(), "corr-1", err)
			assert.Contains(t, logs.String(), tc.level)
			assert.Equal(t, errorReply(err), got)
		})
	}
}
