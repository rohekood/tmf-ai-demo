package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

const rawPGError = `ERROR: duplicate key value violates unique constraint "catalogs_pkey" (SQLSTATE 23505)`

func TestClassifyError_MapsDomainErrors(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		code    string
		message string
	}{
		{"invalid input", domain.ErrInvalidInput, "INVALID_INPUT", "invalid input"},
		{"not found", domain.ErrNotFound, "NOT_FOUND", "record not found"},
		{"already exists", domain.ErrAlreadyExists, "ALREADY_EXISTS", "record already exists"},
		{"specification in use", domain.ErrSpecificationUsed, "CONFLICT", "specification is in use"},
		{"domain internal", domain.ErrInternal, "INTERNAL", "internal error"},
		{"unknown error", errors.New(rawPGError), "INTERNAL", "internal error"},
		{"wrapped domain error keeps only the sentinel text", fmt.Errorf("create: %w: %s", domain.ErrAlreadyExists, rawPGError), "ALREADY_EXISTS", "record already exists"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, message := classifyError(tc.err)
			assert.Equal(t, tc.code, code)
			assert.Equal(t, tc.message, message)
			assert.Equal(t, map[string]string{"error": tc.message, "code": tc.code}, errorReply(tc.err))
			assert.NotContains(t, errorReply(tc.err)["error"], "SQLSTATE")
		})
	}
}

func TestRabbitMQHandler_ReplyError_NeverLeaksRawError(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	pub := new(MockPublisher)
	ctx := replyCtx()
	pub.On("PublishToQueue", ctx, "reply_queue", "corr-1", map[string]string{"error": "internal error", "code": "INTERNAL"}).Return(nil).Once()

	(&RabbitMQHandler{publisher: pub}).replyError(ctx, errors.New(rawPGError))

	pub.AssertExpectations(t)
	call := fmt.Sprint(pub.Calls[0].Arguments[3])
	assert.False(t, strings.Contains(call, "SQLSTATE") || strings.Contains(call, "catalogs_pkey"))
	// The detail goes to the log together with the correlation id.
	assert.Contains(t, logs.String(), "SQLSTATE 23505")
	assert.Contains(t, logs.String(), "correlation_id=corr-1")
}

func TestRabbitMQHandler_ReplyError_DomainErrorKeepsMessageAndIsNotLoggedAsInternal(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	pub := new(MockPublisher)
	ctx := replyCtx()
	pub.On("PublishToQueue", ctx, "reply_queue", "corr-1", map[string]string{"error": "record already exists", "code": "ALREADY_EXISTS"}).Return(nil).Once()

	(&RabbitMQHandler{publisher: pub}).replyError(ctx, fmt.Errorf("%w: %s", domain.ErrAlreadyExists, rawPGError))

	pub.AssertExpectations(t)
	assert.Empty(t, logs.String())
}

func TestCatalogRPCHandler_ReplyError_Codes(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	tests := []struct {
		name string
		err  error
		want map[string]string
	}{
		{"not found", domain.ErrNotFound, map[string]string{"error": "record not found", "code": "NOT_FOUND"}},
		{"invalid input", domain.ErrInvalidInput, map[string]string{"error": "invalid input", "code": "INVALID_INPUT"}},
		{"raw pg error", errors.New(rawPGError), map[string]string{"error": "internal error", "code": "INTERNAL"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pub := new(MockPublisher)
			ctx := replyCtx()
			pub.On("PublishToQueue", ctx, "reply_queue", "corr-1", tc.want).Return(nil).Once()

			h := NewCatalogRPCHandler(new(MockOfferingRepo), pub, logger)
			require.NoError(t, h.replyError(ctx, tc.err))
			pub.AssertExpectations(t)
		})
	}
	assert.Contains(t, logs.String(), "SQLSTATE 23505")
	assert.Contains(t, logs.String(), "correlation_id=corr-1")
}

type createCatalogFn func(context.Context, ports.CreateCatalogInput) (*domain.Catalog, error)

func (f createCatalogFn) Execute(ctx context.Context, in ports.CreateCatalogInput) (*domain.Catalog, error) {
	return f(ctx, in)
}

func TestRabbitMQHandler_CreateCatalog_DuplicateRepliesAlreadyExists(t *testing.T) {
	pub := new(MockPublisher)
	ctx := replyCtx()
	pub.On("PublishToQueue", mock.Anything, "reply_queue", "corr-1", map[string]string{"error": "record already exists", "code": "ALREADY_EXISTS"}).Return(nil).Once()
	h := &RabbitMQHandler{publisher: pub, createCatalogUC: createCatalogFn(func(context.Context, ports.CreateCatalogInput) (*domain.Catalog, error) {
		return nil, fmt.Errorf("%w: %s", domain.ErrAlreadyExists, rawPGError)
	})}

	assert.NoError(t, h.handleCreateCatalog(ctx, []byte(`{"name":"c"}`)))
	pub.AssertExpectations(t)
}

func TestClassifyError_ValidationDetailReachesReply(t *testing.T) {
	err := fmt.Errorf("create catalog: %w", domain.NewValidationError("name is required"))
	code, message := classifyError(err)
	assert.Equal(t, "INVALID_INPUT", code)
	assert.Equal(t, "invalid input: name is required", message)
	assert.Equal(t, map[string]string{"error": "invalid input: name is required", "code": "INVALID_INPUT"}, errorReply(err))
}
