package erasure_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
)

func TestParseDeleted(t *testing.T) {
	id, err := erasure.ParseDeleted([]byte(` {"id": "customer-1", "extra": 1} `))
	require.NoError(t, err)
	assert.Equal(t, "customer-1", id)
}

func TestParseDeletedMapsAMalformedBodyToPermanent(t *testing.T) {
	for name, body := range map[string]string{
		"empty":         ``,
		"blank":         `   `,
		"array":         `[]`,
		"null":          `null`,
		"number":        `42`,
		"string":        `"customer-1"`,
		"broken json":   `{"id":`,
		"no id":         `{}`,
		"id null":       `{"id": null}`,
		"id number":     `{"id": 42}`,
		"id object":     `{"id": {"a": 1}}`,
		"id blank":      `{"id": "  "}`,
		"id too long":   `{"id": "` + strings.Repeat("x", 256) + `"}`,
		"id wrong type": `{"id": true}`,
	} {
		id, err := erasure.ParseDeleted([]byte(body))
		require.Error(t, err, name)
		assert.Empty(t, id, name)
		assert.ErrorIs(t, err, rabbitmq.ErrPermanent, "%s: dead-lettered without retries", name)
	}
}

func TestHandlerRunsTheEraseForTheID(t *testing.T) {
	var got string
	h := erasure.Handler(func(_ context.Context, id string) error { got = id; return nil })
	require.NoError(t, h(context.Background(), []byte(`{"id":"c-9"}`)))
	assert.Equal(t, "c-9", got)
}

func TestHandlerDoesNotEraseAMalformedBody(t *testing.T) {
	called := false
	h := erasure.Handler(func(context.Context, string) error { called = true; return nil })
	err := h(context.Background(), []byte(`{"id": 1}`))
	assert.ErrorIs(t, err, rabbitmq.ErrPermanent)
	assert.False(t, called)
}

func TestHandlerLeavesAStorageFailureRetryable(t *testing.T) {
	storage := errors.New("connection refused")
	h := erasure.Handler(func(context.Context, string) error { return storage })
	err := h(context.Background(), []byte(`{"id":"c-1"}`))
	require.ErrorIs(t, err, storage, "the failure comes back, so the message is not acknowledged")
	assert.False(t, rabbitmq.IsPermanent(err), "a storage error is retried")
}
