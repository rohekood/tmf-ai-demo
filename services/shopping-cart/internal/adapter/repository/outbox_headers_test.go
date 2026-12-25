package repository_test

import (
	"context"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// saveOneEvent saves a cart with one outbox event under ctx and returns the stored headers
// column as text ("" when NULL).
func saveOneEvent(t *testing.T, ctx context.Context) string {
	t.Helper()
	db := setupDB(t)
	repo := repository.NewCartRepository(db)
	cartID, evtID := uuid.NewString(), uuid.NewString()
	cart := &domain.Cart{ID: cartID, Status: domain.CartStatusActive, Version: 1, ValidForEnd: time.Now().UTC().Add(time.Hour)}
	events := []domain.OutboxEvent{{
		ID: evtID, Topic: "evt.cart.session.updated", Payload: []byte(`{}`),
		Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC(),
	}}
	require.NoError(t, repo.Save(ctx, cart, events))
	var headers string
	require.NoError(t, db.Raw("SELECT COALESCE(headers::text, '') FROM outbox_events WHERE id = ?", evtID).Scan(&headers).Error)
	return headers
}

// A consumed message's user (X-User-ID) and correlation id reach the outbox row, under the keys
// of the GAP-012 contract (docs/design/01 s.4.2).
func TestSave_StoresConsumedUserAndCorrelationOnOutboxRow(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")

	headers := saveOneEvent(t, ctx)

	assert.JSONEq(t, `{"user":"auth0|alice","X-User-ID":"auth0|alice","X-Correlation-ID":"corr-1"}`, headers)
}

// The BFF-style `user` context key is used when there is no consumed X-User-ID.
func TestSave_StoresUserFromTheUserContextKey(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUser, "bob")

	assert.JSONEq(t, `{"user":"bob","X-User-ID":"bob"}`, saveOneEvent(t, ctx))
}

// A row never holds the caller's bearer token, under the rabbitmq key it is carried by, nor
// any claims: the row sits at rest in the database.
func TestSave_NeverStoresAuthorization(t *testing.T) {
	const token = "Bearer eyJ.secret.token"
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), token)

	headers := saveOneEvent(t, ctx)

	assert.NotContains(t, headers, "secret")
	assert.NotContains(t, headers, "Authorization")
	assert.NotContains(t, headers, "authorization")
	assert.JSONEq(t, `{"user":"alice","X-User-ID":"alice"}`, headers)
}

// Without a user or correlation id the column stays NULL.
func TestSave_NoHeadersWithoutUserOrCorrelation(t *testing.T) {
	assert.Equal(t, "", saveOneEvent(t, context.Background()))
}

// SaveEvents writes cart-less outbox rows with the acting user's headers, so the relay publishes
// them as that user's events; it never stores an Authorization either.
func TestEventStore_SaveEventsStoresTheUserHeaders(t *testing.T) {
	db := setupDB(t)
	store := repository.NewEventStore(db)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-9")
	evtID := uuid.NewString()

	require.NoError(t, store.SaveEvents(ctx, []domain.OutboxEvent{{
		ID: evtID, Topic: rabbitmq.EvtCartItemAddFailed, Payload: []byte(`{"cartId":"c"}`),
		Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC(),
	}}))

	var row struct{ Topic, Status, Headers string }
	require.NoError(t, db.Raw("SELECT topic, status, headers::text AS headers FROM outbox_events WHERE id = ?", evtID).Scan(&row).Error)
	assert.Equal(t, rabbitmq.EvtCartItemAddFailed, row.Topic)
	assert.Equal(t, domain.OutboxStatusPending, row.Status)
	assert.JSONEq(t, `{"user":"auth0|alice","X-User-ID":"auth0|alice","X-Correlation-ID":"corr-9"}`, row.Headers)
}

func TestEventStore_SaveEventsNothingAndErrors(t *testing.T) {
	store := repository.NewEventStore(setupDB(t))

	assert.NoError(t, store.SaveEvents(context.Background(), nil))

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	assert.Error(t, store.SaveEvents(cancelled, []domain.OutboxEvent{{ID: uuid.NewString(), Topic: "t", Payload: []byte(`{}`), Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC()}}))
}
