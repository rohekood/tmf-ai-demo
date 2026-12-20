package rabbitmq

import (
	"context"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
)

func TestInjectContextHeaders(t *testing.T) {
	tests := []struct {
		name     string
		ctx      context.Context
		expected amqp.Table
	}{
		{
			name: "All headers present",
			ctx: func() context.Context {
				ctx := context.Background()
				ctx = context.WithValue(ctx, Key(HeaderCorrelationID), "12345")
				ctx = context.WithValue(ctx, Key(HeaderUser), "test-user")
				ctx = context.WithValue(ctx, Key(HeaderAuthorization), "Bearer token")
				return ctx
			}(),
			expected: amqp.Table{
				HeaderCorrelationID: "12345",
				HeaderUser:          "test-user",
				HeaderAuthorization: "Bearer token",
			},
		},
		{
			name: "Typed context keys and user id",
			ctx: func() context.Context {
				ctx := context.Background()
				ctx = context.WithValue(ctx, Key(HeaderCorrelationID), "from-key")
				ctx = context.WithValue(ctx, ContextKeyCorrelationID, "from-typed-key")
				ctx = context.WithValue(ctx, Key(HeaderUserID), "u-1")
				ctx = context.WithValue(ctx, ContextKeyUser, "alice")
				return ctx
			}(),
			expected: amqp.Table{
				HeaderCorrelationID: "from-typed-key", // ContextKeyCorrelationID overrides
				HeaderUserID:        "u-1",
				HeaderUser:          "alice",
			},
		},
		{
			name: "Plain string authorization key overrides typed key",
			ctx: func() context.Context {
				ctx := context.WithValue(context.Background(), Key(HeaderAuthorization), "Bearer typed")
				return context.WithValue(ctx, "authorization", "Bearer plain") //nolint:staticcheck // services use the plain string key
			}(),
			expected: amqp.Table{HeaderAuthorization: "Bearer plain"},
		},
		{
			name: "Non-string values are ignored",
			ctx: func() context.Context {
				ctx := context.WithValue(context.Background(), Key(HeaderCorrelationID), 42)
				return context.WithValue(ctx, Key(HeaderAuthorization), []byte("x"))
			}(),
			expected: amqp.Table{},
		},
		{
			name:     "No headers",
			ctx:      context.Background(),
			expected: amqp.Table{},
		},
		{
			name: "Partial headers",
			ctx: func() context.Context {
				ctx := context.Background()
				ctx = context.WithValue(ctx, Key(HeaderCorrelationID), "abcde")
				return ctx
			}(),
			expected: amqp.Table{
				HeaderCorrelationID: "abcde",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := injectContextHeaders(tt.ctx)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestExtractContextHeaders_IgnoresNonStringValues(t *testing.T) {
	ctx := extractContextHeaders(amqp.Table{"n": int32(5), "s": "v"})
	assert.Equal(t, "v", ctx.Value(Key("s")))
	assert.Nil(t, ctx.Value(Key("n")))
}

func TestExtractContextHeaders(t *testing.T) {
	tests := []struct {
		name         string
		headers      amqp.Table
		expectedKeys map[string]string
	}{
		{
			name: "All headers present",
			headers: amqp.Table{
				HeaderCorrelationID: "12345",
				HeaderUser:          "test-user",
				HeaderAuthorization: "Bearer token",
			},
			expectedKeys: map[string]string{
				HeaderCorrelationID: "12345",
				HeaderUser:          "test-user",
				HeaderAuthorization: "Bearer token",
			},
		},
		{
			name:         "No headers",
			headers:      nil,
			expectedKeys: map[string]string{},
		},
		{
			name:         "Empty headers",
			headers:      amqp.Table{},
			expectedKeys: map[string]string{},
		},
		{
			name: "Partial headers",
			headers: amqp.Table{
				HeaderCorrelationID: "abcde",
			},
			expectedKeys: map[string]string{
				HeaderCorrelationID: "abcde",
				HeaderUser:          "", // missing
				HeaderAuthorization: "", // missing
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := extractContextHeaders(tt.headers)

			for k, want := range tt.expectedKeys {
				gotVal := ctx.Value(Key(k))
				if want == "" {
					assert.Nil(t, gotVal, "expected key %s to be missing/nil", k)
				} else {
					assert.Equal(t, want, gotVal, "expected key %s = %v", k, want)
				}
			}
		})
	}
}
