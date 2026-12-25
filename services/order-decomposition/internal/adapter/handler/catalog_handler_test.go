package handler_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/handler"
	"tmf/services/order-decomposition/internal/core/domain"
)

type fakeSync struct {
	changed []domain.ServiceSpec
	deleted []string
	at      time.Time
	err     error
}

func (f *fakeSync) SpecificationChanged(_ context.Context, s domain.ServiceSpec) error {
	f.changed = append(f.changed, s)
	return f.err
}

func (f *fakeSync) SpecificationDeleted(_ context.Context, id string, at time.Time) error {
	f.deleted, f.at = append(f.deleted, id), at
	return f.err
}

func (f *fakeSync) EnsureLoaded(context.Context) error { return nil }
func (f *fakeSync) Resync(context.Context) error       { return nil }

const changedEvent = `{"serviceSpecification":{"id":"CFS_HSI","name":"x","@type":"CustomerFacingServiceSpecification",
	"lifecycleStatus":"Active","lastUpdate":"2026-12-24T10:00:00Z","serviceSpecCharacteristic":[{"name":"ProfileID"}],
	"serviceSpecRelationship":[{"id":"RFS_GPON","relationshipType":"dependency"}],"productOffering":[{"id":"PO_A"}]}}`

func TestHandleSpecificationChanged_ReplicatesTheSpecification(t *testing.T) {
	uc := &fakeSync{}

	require.NoError(t, handler.NewCatalogHandler(uc).HandleSpecificationChanged(context.Background(), []byte(changedEvent)))

	require.Len(t, uc.changed, 1)
	assert.Equal(t, "CFS_HSI", uc.changed[0].ID)
	assert.Equal(t, []string{"RFS_GPON"}, uc.changed[0].Dependencies)
	assert.Equal(t, []string{"PO_A"}, uc.changed[0].Offerings)
}

func TestHandleSpecificationChanged_FailureClasses(t *testing.T) {
	h := handler.NewCatalogHandler(&fakeSync{})
	t.Run("not JSON is permanent", func(t *testing.T) {
		assert.True(t, rabbitmq.IsPermanent(h.HandleSpecificationChanged(context.Background(), []byte(`{`))))
	})
	t.Run("a specification that cannot be stored is permanent", func(t *testing.T) {
		err := h.HandleSpecificationChanged(context.Background(), []byte(`{"serviceSpecification":{"id":"x"}}`))
		assert.True(t, rabbitmq.IsPermanent(err))
		assert.ErrorIs(t, err, domain.ErrInvalidEvent)
	})
	t.Run("a storage failure is retried", func(t *testing.T) {
		boom := errors.New("db down")
		err := handler.NewCatalogHandler(&fakeSync{err: boom}).HandleSpecificationChanged(context.Background(), []byte(changedEvent))
		assert.ErrorIs(t, err, boom)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
}

func TestHandleSpecificationDeleted(t *testing.T) {
	uc := &fakeSync{}
	h := handler.NewCatalogHandler(uc)

	require.NoError(t, h.HandleSpecificationDeleted(context.Background(), []byte(`{"id":"x","deletedAt":"2026-12-24T11:00:00+01:00"}`)))
	assert.Equal(t, []string{"x"}, uc.deleted)
	assert.Equal(t, time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), uc.at)

	for name, payload := range map[string]string{"not JSON": `{`, "no id": `{"deletedAt":"2026-12-24T11:00:00Z"}`, "no deletedAt": `{"id":"x"}`} {
		assert.True(t, rabbitmq.IsPermanent(h.HandleSpecificationDeleted(context.Background(), []byte(payload))), name)
	}
	boom := errors.New("db down")
	err := handler.NewCatalogHandler(&fakeSync{err: boom}).HandleSpecificationDeleted(context.Background(), []byte(`{"id":"x","deletedAt":"2026-12-24T11:00:00Z"}`))
	assert.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err))
}
