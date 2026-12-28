package publisher_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-activation/internal/adapter/publisher"
	"tmf/services/service-activation/internal/adapter/repository"
	"tmf/services/service-activation/internal/core/domain"
)

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func newActivation() domain.Activation {
	return domain.New("00000000-0000-4000-8000-000000000001", domain.ActivationRequest{
		ExternalID: "so-1:1.1", ServiceOrderID: "so-1", ItemID: "1.1", SagaID: "saga-1", SpecificationID: "RFS_GPON",
		Characteristics: []domain.Characteristic{{Name: "secret-looking-name", Value: "v"}},
	}, t0)
}

func publish(t *testing.T, db *gorm.DB, ctx context.Context, a domain.Activation) {
	t.Helper()
	require.NoError(t, repository.NewTransactionManager(db).Run(ctx, func(ctx context.Context) error {
		return publisher.NewOutboxPublisher().PublishResult(ctx, a)
	}))
}

func rows(t *testing.T, db *gorm.DB) []repository.OutboxEventModel {
	t.Helper()
	var out []repository.OutboxEventModel
	require.NoError(t, db.Order("created_at").Find(&out).Error)
	return out
}

func TestPublishResult_CompletedIsRoutedToTheCompletedKey(t *testing.T) {
	db := newDB(t)
	a := newActivation()
	a.Complete("mock-nms:so-1:1.1", "test ok", t0.Add(time.Minute))

	publish(t, db, context.Background(), a)

	got := rows(t, db)
	require.Len(t, got, 1)
	assert.Equal(t, "evt.service.activation.completed", got[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, got[0].Status)
	var evt map[string]map[string]any
	require.NoError(t, json.Unmarshal(got[0].Payload, &evt))
	p := evt["serviceActivation"]
	assert.Equal(t, a.ID, p["id"])
	assert.Equal(t, "so-1:1.1", p["externalId"])
	assert.Equal(t, "so-1", p["serviceOrderId"])
	assert.Equal(t, "1.1", p["itemId"])
	assert.Equal(t, "saga-1", p["sagaId"])
	assert.Equal(t, "completed", p["state"])
	assert.Equal(t, "mock-nms:so-1:1.1", p["configurationRef"])
	assert.Equal(t, map[string]any{"result": "passed", "detail": "test ok"}, p["serviceTest"])
	assert.NotContains(t, p, "reason")
	assert.NotContains(t, p, "rolledBack")
	assert.Contains(t, p, "completionDate")
	assert.NotContains(t, string(got[0].Payload), "secret-looking-name", "no characteristics travel in the event")
}

func TestPublishResult_FailedCarriesTheReasonAndWhatWasTested(t *testing.T) {
	db := newDB(t)
	tested := newActivation()
	tested.FailTest("ref-1", "no sync", true, t0.Add(time.Minute))
	rejected := newActivation()
	rejected.ID = "00000000-0000-4000-8000-000000000002"
	rejected.FailRejected("no capacity", t0.Add(time.Minute))

	publish(t, db, context.Background(), tested)
	publish(t, db, context.Background(), rejected)

	got := rows(t, db)
	require.Len(t, got, 2)
	for _, r := range got {
		assert.Equal(t, "evt.service.activation.failed", r.RoutingKey)
	}
	var first, second map[string]map[string]any
	require.NoError(t, json.Unmarshal(got[0].Payload, &first))
	require.NoError(t, json.Unmarshal(got[1].Payload, &second))
	assert.Equal(t, "post-activation test failed: no sync", first["serviceActivation"]["reason"])
	assert.Equal(t, true, first["serviceActivation"]["rolledBack"])
	assert.Equal(t, map[string]any{"result": "failed", "detail": "no sync"}, first["serviceActivation"]["serviceTest"])
	assert.Equal(t, "activation rejected by the network: no capacity", second["serviceActivation"]["reason"])
	assert.NotContains(t, second["serviceActivation"], "serviceTest", "a refused configuration was never tested")
}

func TestPublishResult_StoresOnlyIdentityHeaders(t *testing.T) {
	db := newDB(t)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
	ctx = context.WithValue(ctx, rabbitmq.Key("Authorization"), "Bearer secret")
	a := newActivation()
	a.Complete("r", "d", t0)

	publish(t, db, ctx, a)

	var headers map[string]string
	require.NoError(t, json.Unmarshal(rows(t, db)[0].Headers, &headers))
	assert.Equal(t, map[string]string{rabbitmq.HeaderUserID: "alice", rabbitmq.HeaderCorrelationID: "corr-1"}, headers)
}

func TestPublishResult_WithoutAContextUserOrCorrelationStoresNoHeaders(t *testing.T) {
	db := newDB(t)
	a := newActivation()
	a.Complete("r", "d", t0)
	publish(t, db, context.Background(), a)
	assert.JSONEq(t, `{}`, string(rows(t, db)[0].Headers))
}

func TestPublishResult_NeedsATransaction(t *testing.T) {
	err := publisher.NewOutboxPublisher().PublishResult(context.Background(), newActivation())
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

func TestPublishResult_RollsBackWithTheTransaction(t *testing.T) {
	db := newDB(t)
	a := newActivation()
	a.Complete("r", "d", t0)
	err := repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		require.NoError(t, publisher.NewOutboxPublisher().PublishResult(ctx, a))
		return assert.AnError
	})
	require.Error(t, err)
	assert.Empty(t, rows(t, db), "the event commits or rolls back with the result")
}

func TestPublishDeactivationResult_RoutesByOutcomeAndCarriesTheReason(t *testing.T) {
	db := newDB(t)
	req := domain.DeactivationRequest{ExternalID: "term:1.2", ServiceOrderID: "term", ItemID: "1.2", SagaID: "s", ActivationExternalID: "so:1.2", SpecificationID: "RFS_GPON"}
	done := domain.NewDeactivation("00000000-0000-4000-8000-000000000003", req, t0)
	done.Complete("ref-1", t0.Add(time.Minute))
	refused := domain.NewDeactivation("00000000-0000-4000-8000-000000000004", req, t0)
	refused.Fail("rejected", t0.Add(time.Minute))

	for _, d := range []domain.Deactivation{done, refused} {
		require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			return publisher.NewOutboxPublisher().PublishDeactivationResult(ctx, d)
		}))
	}

	got := rows(t, db)
	require.Len(t, got, 2)
	assert.Equal(t, "evt.service.deactivation.completed", got[0].RoutingKey)
	assert.Equal(t, "evt.service.deactivation.failed", got[1].RoutingKey)
	var first, second map[string]map[string]any
	require.NoError(t, json.Unmarshal(got[0].Payload, &first))
	require.NoError(t, json.Unmarshal(got[1].Payload, &second))
	p := first["serviceDeactivation"]
	assert.Equal(t, "term:1.2", p["externalId"])
	assert.Equal(t, "so:1.2", p["activationExternalId"])
	assert.Equal(t, "completed", p["state"])
	assert.Equal(t, "ref-1", p["configurationRef"])
	assert.NotContains(t, p, "reason")
	assert.Equal(t, "rejected", second["serviceDeactivation"]["reason"])
	assert.ErrorIs(t, publisher.NewOutboxPublisher().PublishDeactivationResult(context.Background(), done), repository.ErrNoTransaction)
}
