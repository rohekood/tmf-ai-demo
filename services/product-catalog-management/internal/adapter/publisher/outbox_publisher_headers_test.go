package publisher_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
)

type plainStringKey string

func lastEvent(t *testing.T) repository.OutboxEventModel {
	t.Helper()
	var ev repository.OutboxEventModel
	require.NoError(t, sharedDB.Order("created_at desc").First(&ev).Error)
	return ev
}

func storedHeaders(t *testing.T, ev repository.OutboxEventModel) map[string]string {
	t.Helper()
	var h map[string]string
	require.NoError(t, json.Unmarshal(ev.Headers, &h))
	return h
}

// assertNoBearerStored fails when the whole outbox row (headers and payload), as stored, holds
// the token or any Authorization key (GAP-012: user JWTs must not sit at rest in outbox_events).
func assertNoBearerStored(t *testing.T, ev repository.OutboxEventModel, token string) {
	t.Helper()
	var raw string
	require.NoError(t, sharedDB.Raw("SELECT row_to_json(e)::text FROM outbox_events e WHERE id = ?", ev.ID).Scan(&raw).Error)
	assert.NotContains(t, raw, token)
	assert.NotContains(t, strings.ToLower(raw), "authorization")
}

func TestOutboxPublisher_CarriesCallerIdentityHeaders(t *testing.T) {
	pub := publisher.NewOutboxPublisher(sharedDB)
	event := domain.CatalogDeletedEvent{ID: "hdr-1"}

	t.Run("typed domain context keys", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), domain.UserContextKey, "alice")
		ctx = context.WithValue(ctx, domain.AuthContextKey, "Bearer typed")

		require.NoError(t, inTx(ctx, func(ctx context.Context) error { return pub.PublishCatalogDeleted(ctx, event) }))

		assert.Equal(t, map[string]string{"user": "alice"}, storedHeaders(t, lastEvent(t)))
		assertNoBearerStored(t, lastEvent(t), "Bearer typed")
	})

	t.Run("plain string context keys", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "user", "bob") //nolint:staticcheck // the publisher reads the plain "user" key
		ctx = context.WithValue(ctx, "Authorization", "Bearer plain") //nolint:staticcheck // a plain "Authorization" key is not a credential carrier and is never stored

		require.NoError(t, inTx(ctx, func(ctx context.Context) error { return pub.PublishCatalogDeleted(ctx, event) }))

		assert.Equal(t, map[string]string{"user": "bob"}, storedHeaders(t, lastEvent(t)))
		assertNoBearerStored(t, lastEvent(t), "Bearer plain")
	})

	t.Run("a bearer token alone is never stored", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), domain.AuthContextKey, "Bearer secret-jwt")

		require.NoError(t, inTx(ctx, func(ctx context.Context) error { return pub.PublishCatalogDeleted(ctx, event) }))

		assert.Empty(t, storedHeaders(t, lastEvent(t)))
		assertNoBearerStored(t, lastEvent(t), "Bearer secret-jwt")
	})

	t.Run("no identity yields empty headers", func(t *testing.T) {
		require.NoError(t, inTx(context.Background(), func(ctx context.Context) error { return pub.PublishCatalogDeleted(ctx, event) }))

		assert.Empty(t, storedHeaders(t, lastEvent(t)))
	})

	t.Run("unrelated key type is ignored", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), plainStringKey("user"), "carol")

		require.NoError(t, inTx(ctx, func(ctx context.Context) error { return pub.PublishCatalogDeleted(ctx, event) }))

		assert.Empty(t, storedHeaders(t, lastEvent(t)))
	})
}

func TestOutboxPublisher_UnserializableEventIsRejectedAndNothingStored(t *testing.T) {
	require.NoError(t, sharedDB.Exec("TRUNCATE TABLE outbox_events").Error)
	pub := publisher.NewOutboxPublisher(sharedDB)
	bad := domain.ProductOfferingCreatedEvent{ProductOffering: &domain.ProductOffering{
		ID: "nan",
		ProductOfferingPrice: []domain.ProductOfferingPrice{{
			Price: domain.Money{Unit: "EUR", Value: math.NaN()},
		}},
	}}

	err := inTx(context.Background(), func(ctx context.Context) error { return pub.PublishProductOfferingCreated(ctx, bad) })

	var jsonErr *json.UnsupportedValueError
	assert.ErrorAs(t, err, &jsonErr)
	var count int64
	require.NoError(t, sharedDB.Model(&repository.OutboxEventModel{}).Count(&count).Error)
	assert.Zero(t, count)
}

// GAP-016: an outbox event is an audited write, so it is refused outside TransactionManager.Run
// (no transaction in the context) and stores nothing.
func TestOutboxPublisher_RefusesAContextWithoutATransaction(t *testing.T) {
	pub := publisher.NewOutboxPublisher(sharedDB)
	var before, after int64
	require.NoError(t, sharedDB.Model(&repository.OutboxEventModel{}).Count(&before).Error)

	err := pub.PublishCatalogDeleted(context.Background(), domain.CatalogDeletedEvent{ID: "bare"})

	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	require.NoError(t, sharedDB.Model(&repository.OutboxEventModel{}).Count(&after).Error)
	assert.Equal(t, before, after)
}
