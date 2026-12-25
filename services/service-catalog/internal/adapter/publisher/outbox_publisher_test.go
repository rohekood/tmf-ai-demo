package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-catalog/internal/adapter/publisher"
	"tmf/services/service-catalog/internal/adapter/repository"
	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/usecase"
)

type flow struct {
	db *gorm.DB
	uc *usecase.SpecificationUseCase
}

func newFlow(t *testing.T) flow {
	t.Helper()
	db := newDB(t)
	uc := usecase.NewSpecificationUseCase(repository.NewSpecificationRepo(db), repository.NewTransactionManager(db),
		publisher.NewOutboxPublisher(), usecase.WithClock(func() time.Time { return time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC) }))
	return flow{db: db, uc: uc}
}

func (f flow) outbox(t *testing.T) []repository.OutboxEventModel {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Order("created_at, id").Find(&rows).Error)
	return rows
}

// userCtx is a request context as the HTTP middleware builds it.
func userCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
}

func TestCreatePatchDelete_EachWritesOneOutboxRowWithTheUserAndCorrelation(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()

	created, err := f.uc.Create(ctx, domain.ServiceSpecification{
		Name: "Voice CFS", Type: domain.TypeCFS, IsBundle: true,
		ValidFor:         domain.TimePeriod{StartDateTime: ptr(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))},
		Characteristics:  []domain.Characteristic{{Name: "Number", ValueType: "string", Configurable: true}},
		Relationships:    []domain.Relationship{{ID: "RFS_GPON", RelationshipType: domain.RelDependency, Role: "access"}},
		ProductOfferings: []string{"PO_VOICE"},
	})
	require.NoError(t, err)
	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.Equal(t, "evt.service.specification.created", rows[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"serviceSpecification":{
		"id":"`+created.ID+`","name":"Voice CFS","version":"1.0","@type":"CustomerFacingServiceSpecification",
		"lifecycleStatus":"In design","isBundle":true,"lastUpdate":"2026-12-24T10:00:00Z",
		"validFor":{"startDateTime":"2026-01-02T03:04:05Z"},
		"serviceSpecCharacteristic":[{"name":"Number","valueType":"string","configurable":true}],
		"serviceSpecRelationship":[{"id":"RFS_GPON","relationshipType":"dependency","role":"access"}],
		"productOffering":[{"id":"PO_VOICE"}]}}`, string(rows[0].Payload))

	desc := "patched"
	_, err = f.uc.Patch(ctx, created.ID, domain.SpecificationPatch{Description: &desc})
	require.NoError(t, err)
	rows = f.outbox(t)
	require.Len(t, rows, 2)
	assert.Equal(t, "evt.service.specification.updated", rows[1].RoutingKey)
	var updated struct {
		Spec struct{ Description string } `json:"serviceSpecification"`
	}
	require.NoError(t, json.Unmarshal(rows[1].Payload, &updated))
	assert.Equal(t, "patched", updated.Spec.Description)

	require.NoError(t, f.uc.Delete(ctx, created.ID))
	rows = f.outbox(t)
	require.Len(t, rows, 3)
	assert.Equal(t, "evt.service.specification.deleted", rows[2].RoutingKey)
	assert.JSONEq(t, `{"id":"`+created.ID+`","deletedAt":"2026-12-24T10:00:00Z"}`, string(rows[2].Payload))
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[2].Headers))
}

func TestEvents_StoreNoHeadersForAContextWithoutIdentity(t *testing.T) {
	f := newFlow(t)

	_, err := f.uc.Create(context.Background(), domain.ServiceSpecification{Name: "Anon", Type: domain.TypeRFS})

	require.NoError(t, err)
	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{}`, string(rows[0].Headers))
}

func TestFailedWrites_LeaveNoOutboxRow(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	_, err := f.uc.Create(ctx, domain.ServiceSpecification{Name: "Dup", Type: domain.TypeRFS})
	require.NoError(t, err)
	require.Len(t, f.outbox(t), 1)

	_, err = f.uc.Create(ctx, domain.ServiceSpecification{Name: "Dup", Type: domain.TypeRFS})
	assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	_, err = f.uc.Create(ctx, domain.ServiceSpecification{Name: "", Type: domain.TypeRFS})
	assert.Error(t, err)
	assert.ErrorIs(t, f.uc.Delete(ctx, "RFS_GPON"), domain.ErrInUse)
	assert.ErrorIs(t, f.uc.Delete(ctx, "missing"), domain.ErrNotFound)
	bad := "Nope"
	_, err = f.uc.Patch(ctx, "RFS_GPON", domain.SpecificationPatch{LifecycleStatus: &bad})
	assert.Error(t, err)

	assert.Len(t, f.outbox(t), 1, "only the first create left an event")
}

// The state change and its event commit or roll back together: an event that cannot be written
// rolls the specification back, and a later failure in the same transaction rolls the event back.
func TestStateAndEvent_RollBackTogether(t *testing.T) {
	f := newFlow(t)
	tm := repository.NewTransactionManager(f.db)
	repo := repository.NewSpecificationRepo(f.db)
	pub := publisher.NewOutboxPublisher()
	spec := domain.ServiceSpecification{ID: "x1", Name: "X", Version: "1.0", Type: domain.TypeRFS, LifecycleStatus: domain.StatusActive}
	boom := errors.New("boom")

	err := tm.Run(context.Background(), func(ctx context.Context) error {
		if err := repo.Create(ctx, &spec); err != nil {
			return err
		}
		if err := pub.PublishSpecificationCreated(ctx, spec); err != nil {
			return err
		}
		return boom
	})
	require.ErrorIs(t, err, boom)
	assert.Empty(t, f.outbox(t), "the event rolled back with the specification")
	var n int64
	require.NoError(t, f.db.Table("service_specifications").Where("id = ?", "x1").Count(&n).Error)
	assert.Zero(t, n, "the specification rolled back with the event")

	// The other way round: the event cannot be written (its payload column is dropped), so the
	// specification that was written first is rolled back too.
	require.NoError(t, f.db.Exec("ALTER TABLE outbox_events RENAME COLUMN payload TO payload_gone").Error)
	_, err = f.uc.Create(context.Background(), domain.ServiceSpecification{Name: "Y", Type: domain.TypeRFS})
	require.Error(t, err)
	require.NoError(t, f.db.Table("service_specifications").Where("name = ?", "Y").Count(&n).Error)
	assert.Zero(t, n)
}

func TestPublish_OutsideATransactionIsRefused(t *testing.T) {
	pub := publisher.NewOutboxPublisher()
	spec := domain.ServiceSpecification{ID: "x"}
	ctx := context.Background()

	assert.ErrorIs(t, pub.PublishSpecificationCreated(ctx, spec), repository.ErrNoTransaction)
	assert.ErrorIs(t, pub.PublishSpecificationUpdated(ctx, spec), repository.ErrNoTransaction)
	assert.ErrorIs(t, pub.PublishSpecificationDeleted(ctx, "x", time.Now()), repository.ErrNoTransaction)
}

func TestOutboxEvents_IsNotAudited(t *testing.T) {
	f := newFlow(t)
	_, err := f.uc.Create(userCtx(), domain.ServiceSpecification{Name: "A", Type: domain.TypeRFS})
	require.NoError(t, err)

	var triggers, audited int64
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM information_schema.triggers WHERE event_object_table = 'outbox_events'`).Scan(&triggers).Error)
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'outbox_events'`).Scan(&audited).Error)
	assert.Zero(t, triggers)
	assert.Zero(t, audited)
}

func ptr[T any](v T) *T { return &v }
