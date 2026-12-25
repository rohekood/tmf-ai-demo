package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEventStore struct {
	ctx    context.Context
	events []domain.OutboxEvent
	err    error
}

func (s *fakeEventStore) SaveEvents(ctx context.Context, events []domain.OutboxEvent) error {
	s.ctx, s.events = ctx, events
	return s.err
}

func TestReportAddFailed_RecordsTheEventInTheOutbox(t *testing.T) {
	store := &fakeEventStore{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|alice")

	err := usecase.NewReportAddFailureUseCase(store).ReportAddFailed(ctx,
		ports.AddFailure{CartID: "c1", OfferingID: "o1", Quantity: 2, Reason: ports.AddFailedPriceNotSynced})

	require.NoError(t, err)
	assert.Equal(t, "auth0|alice", store.ctx.Value(rabbitmq.ContextKeyUserID), "the store sees the user of the command")
	require.Len(t, store.events, 1)
	e := store.events[0]
	assert.Equal(t, rabbitmq.EvtCartItemAddFailed, e.Topic)
	assert.Equal(t, domain.OutboxStatusPending, e.Status)
	assert.NotEmpty(t, e.ID)
	var p map[string]any
	require.NoError(t, json.Unmarshal(e.Payload, &p))
	assert.Equal(t, "evt.cart.item.add_failed", p["eventType"])
	assert.Equal(t, "c1", p["cartId"])
	assert.Equal(t, "o1", p["offeringId"])
	assert.EqualValues(t, 2, p["quantity"])
	assert.Equal(t, "PRICE_NOT_SYNCED", p["reason"])
	assert.NotEmpty(t, p["message"])
	assert.NotEmpty(t, p["failedAt"])
}

func TestReportAddFailed_UnknownReasonBecomesGeneric(t *testing.T) {
	store := &fakeEventStore{}

	require.NoError(t, usecase.NewReportAddFailureUseCase(store).ReportAddFailed(context.Background(),
		ports.AddFailure{CartID: "c1", OfferingID: "o1", Reason: "SOMETHING_NEW"}))

	var p map[string]any
	require.NoError(t, json.Unmarshal(store.events[0].Payload, &p))
	assert.Equal(t, ports.AddFailedGeneric, p["reason"])
}

func TestReportAddFailed_StoreErrorIsReturned(t *testing.T) {
	store := &fakeEventStore{err: errors.New("db down")}

	err := usecase.NewReportAddFailureUseCase(store).ReportAddFailed(context.Background(), ports.AddFailure{CartID: "c1", OfferingID: "o1"})

	assert.ErrorContains(t, err, "db down")
}

func TestReportAddFailed_ConfigurationReasons(t *testing.T) {
	cases := map[string]struct {
		f    ports.AddFailure
		want string
	}{
		"invalid shows the configurator's violation text": {
			ports.AddFailure{CartID: "c1", OfferingID: "o1", Reason: ports.AddFailedConfigInvalid, Detail: "Router needs an access line."},
			"Router needs an access line."},
		"invalid without a detail has a standard text": {
			ports.AddFailure{CartID: "c1", OfferingID: "o1", Reason: ports.AddFailedConfigInvalid},
			"This item cannot be combined with the items in your cart."},
		"no verdict": {
			ports.AddFailure{CartID: "c1", OfferingID: "o1", Reason: ports.AddFailedConfiguratorDown},
			"The compatibility check is not available right now. Please try again in a moment."},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := &fakeEventStore{}
			require.NoError(t, usecase.NewReportAddFailureUseCase(store).ReportAddFailed(context.Background(), tc.f))
			var p map[string]any
			require.NoError(t, json.Unmarshal(store.events[0].Payload, &p))
			assert.Equal(t, tc.f.Reason, p["reason"])
			assert.Equal(t, tc.want, p["message"])
		})
	}
}
