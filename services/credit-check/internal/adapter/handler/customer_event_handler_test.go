package handler_test

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/handler"
	"tmf/services/credit-check/internal/core/domain"
)

type recorded struct {
	id    string
	since time.Time
}

type fakeEvents struct {
	calls []recorded
	err   error
}

func (f *fakeEvents) RecordCustomerSince(_ context.Context, id string, since time.Time) error {
	f.calls = append(f.calls, recorded{id, since})
	return f.err
}

func newEventHandler(uc *fakeEvents) *handler.CustomerEventHandler {
	return handler.NewCustomerEventHandler(uc, slog.New(slog.DiscardHandler))
}

func TestHandleCustomerRecordsValidForStart(t *testing.T) {
	uc := &fakeEvents{}
	err := newEventHandler(uc).HandleCustomer(context.Background(),
		[]byte(`{"id":"c-1","name":"x","validForStart":"2022-03-01T10:00:00Z","createdAt":"2024-01-01T00:00:00Z"}`))
	require.NoError(t, err)
	require.Len(t, uc.calls, 1)
	assert.Equal(t, "c-1", uc.calls[0].id)
	assert.True(t, time.Date(2022, 3, 1, 10, 0, 0, 0, time.UTC).Equal(uc.calls[0].since))
}

// A missing or zero validForStart falls back to createdAt.
func TestHandleCustomerFallsBackToCreatedAt(t *testing.T) {
	for _, body := range []string{
		`{"id":"c-1","createdAt":"2024-01-01T00:00:00.123456Z"}`,
		`{"id":"c-1","validForStart":"0001-01-01T00:00:00Z","createdAt":"2024-01-01T00:00:00.123456Z"}`,
	} {
		uc := &fakeEvents{}
		require.NoError(t, newEventHandler(uc).HandleCustomer(context.Background(), []byte(body)))
		require.Len(t, uc.calls, 1, body)
		assert.Equal(t, 2024, uc.calls[0].since.Year())
	}
}

// Nothing to learn from an event without a start date: it is acknowledged, not dead-lettered.
func TestHandleCustomerSkipsAnEventWithoutADate(t *testing.T) {
	for _, body := range []string{`{"id":"c-1"}`, `{"id":"c-1","validForStart":"0001-01-01T00:00:00Z","createdAt":"0001-01-01T00:00:00Z"}`} {
		uc := &fakeEvents{}
		require.NoError(t, newEventHandler(uc).HandleCustomer(context.Background(), []byte(body)))
		assert.Empty(t, uc.calls, body)
	}
}

func TestHandleCustomerDeadLettersAnEventThatCanNeverBeApplied(t *testing.T) {
	for name, body := range map[string]string{
		"not json":    `nope`,
		"id not text": `{"id":5,"createdAt":"2024-01-01T00:00:00Z"}`,
		"bad date":    `{"id":"c-1","validForStart":"yesterday"}`,
		"bad created": `{"id":"c-1","createdAt":"yesterday"}`,
		"no id":       `{"createdAt":"2024-01-01T00:00:00Z"}`,
	} {
		uc := &fakeEvents{err: domain.ErrInvalidCustomerEvent}
		err := newEventHandler(uc).HandleCustomer(context.Background(), []byte(body))
		require.Error(t, err, name)
		assert.True(t, rabbitmq.IsPermanent(err), name)
	}
}

// A storage failure is retried by redelivery, not dead-lettered.
func TestHandleCustomerReturnsAStorageFailure(t *testing.T) {
	boom := errors.New("db down")
	err := newEventHandler(&fakeEvents{err: boom}).HandleCustomer(context.Background(), []byte(`{"id":"c-1","createdAt":"2024-01-01T00:00:00Z"}`))
	require.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err))
}

func TestCustomerEventBindSubscribesCreatedAndUpdated(t *testing.T) {
	c := &recordingConsumer{}
	require.NoError(t, newEventHandler(&fakeEvents{}).Bind(c))
	assert.Equal(t, []string{"evt.customer.created", "evt.customer.updated"}, c.keys)

	err := newEventHandler(&fakeEvents{}).Bind(&recordingConsumer{err: errors.New("refused")})
	require.ErrorContains(t, err, "failed to bind evt.customer.created")
}
