package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/usecase"
)

type fakeRepo struct {
	saved  []domain.Decomposition
	events []*domain.OutboxEvent
	stored bool
	err    error
}

func (f *fakeRepo) SaveDecomposition(_ context.Context, d domain.Decomposition, evt *domain.OutboxEvent) (bool, error) {
	f.saved = append(f.saved, d)
	f.events = append(f.events, evt)
	return f.stored, f.err
}

func (f *fakeRepo) PruneOutbox(context.Context, time.Time) (int64, error) { return 0, nil }

// fakeStore is the replica: a fixed catalog, or a failure.
type fakeStore struct {
	catalog domain.Catalog
	err     error

	upserted []domain.ServiceSpec
	removed  []string
	removeAt time.Time
	marked   []time.Time
	failOn   string // "upsert" or "mark" fails with err
}

func (f *fakeStore) UpsertSpecification(_ context.Context, s domain.ServiceSpec) error {
	f.upserted = append(f.upserted, s)
	if f.failOn == "upsert" {
		return f.err
	}
	return nil
}

func (f *fakeStore) RemoveSpecification(_ context.Context, id string, at time.Time) error {
	f.removed, f.removeAt = append(f.removed, id), at
	return f.err
}

func (f *fakeStore) LoadCatalog(context.Context) (domain.Catalog, error) {
	if f.failOn == "" {
		return f.catalog, f.err
	}
	return f.catalog, nil
}

func (f *fakeStore) MarkCatalogLoaded(_ context.Context, at time.Time) error {
	f.marked = append(f.marked, at)
	if f.failOn == "mark" {
		return f.err
	}
	return nil
}

// broadband is the catalog as services/service-catalog seeds it.
func broadband() *fakeStore {
	return &fakeStore{catalog: domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "CFS_HSI", Type: domain.TypeCFS, LifecycleStatus: "Active", Dependencies: []string{"RFS_GPON"},
			Offerings: []string{"PO_FIBER_1G_BUNDLE", "PO_FIBER_SERVICE"}, Characteristics: []string{"ProfileID", "QoS", "SiteID"}},
		{ID: "RFS_GPON", Type: domain.TypeRFS, LifecycleStatus: "Active"},
		{ID: "RFS_CPE", Type: domain.TypeRFS, LifecycleStatus: "Active", Offerings: []string{"PO_WIFI6_ROUTER"}},
	})}
}

func evt(items string) domain.OrderCompletedEvent {
	return domain.OrderCompletedEvent{SagaID: "saga", OrderID: uuid.NewString(), CustomerID: "c", Items: []byte(items)}
}

func TestOrderCompleted_QueuesTheServiceOrderCommand(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband(), nil)
	e := evt(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE"}]`)

	require.NoError(t, uc.OrderCompleted(context.Background(), e))

	require.Len(t, repo.saved, 1)
	out := repo.events[0]
	require.NotNil(t, out)
	assert.Equal(t, "cmd.service.order.create", out.Topic)
	assert.Equal(t, domain.OutboxStatusPending, out.Status)
	assert.NotEmpty(t, out.ID)
	var payload domain.ServiceOrder
	require.NoError(t, json.Unmarshal(out.Payload, &payload))
	assert.Equal(t, repo.saved[0].ServiceOrder, payload)
	assert.Equal(t, e.OrderID, payload.OrderID)
}

// The Fiber 1G bundle ordered with the Wifi 6 router: CFS_HSI, RFS_GPON and RFS_CPE, nothing unmapped.
func TestOrderCompleted_ADeviceItemYieldsAnRFSCPEItem(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband(), nil)

	require.NoError(t, uc.OrderCompleted(context.Background(),
		evt(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE"},{"id":"2","offeringId":"PO_WIFI6_ROUTER"}]`)))

	require.Len(t, repo.saved, 1)
	got := []string{}
	for _, it := range repo.saved[0].ServiceOrder.Items {
		got = append(got, it.ID+"="+it.Service.ServiceSpecification.ID)
	}
	assert.Equal(t, []string{"1.1=CFS_HSI", "1.2=RFS_GPON", "2.1=RFS_CPE"}, got)
	assert.Empty(t, repo.saved[0].UnmappedItems)
	assert.NotNil(t, repo.events[0], "the command is queued")
}

func TestOrderCompleted_NothingToDecomposeQueuesNoCommand(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband(), nil)

	require.NoError(t, uc.OrderCompleted(context.Background(), evt(`[{"id":"1","offeringId":"PO_UNLINKED"}]`)))

	require.Len(t, repo.saved, 1, "the decomposition is stored for the redelivery check")
	assert.Nil(t, repo.events[0])
	assert.Equal(t, []string{"1"}, repo.saved[0].UnmappedItems)
}

func TestOrderCompleted_RedeliveryIsNotAnError(t *testing.T) {
	repo := &fakeRepo{stored: false}
	uc := usecase.NewDecompositionUseCase(repo, broadband(), nil)

	require.NoError(t, uc.OrderCompleted(context.Background(), evt(`[]`)))
}

func TestOrderCompleted_Errors(t *testing.T) {
	uc := usecase.NewDecompositionUseCase(&fakeRepo{}, broadband(), nil)

	err := uc.OrderCompleted(context.Background(), domain.OrderCompletedEvent{OrderID: "x"})
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)

	err = uc.OrderCompleted(context.Background(), evt(`"items"`))
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)

	boom := errors.New("db down")
	uc = usecase.NewDecompositionUseCase(&fakeRepo{err: boom}, broadband(), nil)
	assert.ErrorIs(t, uc.OrderCompleted(context.Background(), evt(`[]`)), boom)
}

// The replica is the source of the rules: a link configured for an offering the catalog does not
// link decomposes it, and the matrix rides on the CFS item.
func TestOrderCompleted_UsesTheCatalogRulesAndTheConfiguredLinks(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband(), map[string]string{"generated-1": "CFS_HSI"})

	require.NoError(t, uc.OrderCompleted(context.Background(),
		evt(`[{"id":"1","offeringId":"generated-1","productConfig":{"Speed":"1000"}}]`)))

	items := repo.saved[0].ServiceOrder.Items
	require.Len(t, items, 2)
	assert.Equal(t, "CFS_HSI", items[0].Service.ServiceSpecification.ID)
	assert.Equal(t, []domain.ServiceCharacteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}}, items[0].Service.ServiceCharacteristic)
}

// Before the replica is loaded nothing can be decomposed, and that must be retried, not
// dead-lettered and not stored as "no rule".
func TestOrderCompleted_ACatalogNotLoadedYetStoresNothingAndFailsTransiently(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, &fakeStore{catalog: domain.NewCatalog(false, nil)}, nil)

	err := uc.OrderCompleted(context.Background(), evt(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE"}]`))

	assert.ErrorIs(t, err, domain.ErrCatalogNotLoaded)
	assert.NotErrorIs(t, err, domain.ErrInvalidEvent)
	assert.Empty(t, repo.saved)
}

func TestOrderCompleted_ReplicaFailureIsReturnedForRetry(t *testing.T) {
	boom := errors.New("db down")
	repo := &fakeRepo{}
	uc := usecase.NewDecompositionUseCase(repo, &fakeStore{err: boom}, nil)

	err := uc.OrderCompleted(context.Background(), evt(`[]`))

	assert.ErrorIs(t, err, boom)
	assert.Empty(t, repo.saved)
}

type fakeSource struct {
	specs []domain.ServiceSpec
	err   error
	calls int
}

func (f *fakeSource) ListSpecifications(context.Context) ([]domain.ServiceSpec, error) {
	f.calls++
	return f.specs, f.err
}

func TestCatalogSync_AppliesEventsToTheReplica(t *testing.T) {
	store := &fakeStore{}
	uc := usecase.NewCatalogSyncUseCase(store, &fakeSource{})
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

	require.NoError(t, uc.SpecificationChanged(context.Background(), domain.ServiceSpec{ID: "a"}))
	require.NoError(t, uc.SpecificationDeleted(context.Background(), "b", at))

	assert.Equal(t, []domain.ServiceSpec{{ID: "a"}}, store.upserted)
	assert.Equal(t, []string{"b"}, store.removed)
	assert.Equal(t, at, store.removeAt)
}

func TestCatalogSync_EnsureLoadedLoadsOnceAndMarksTheReplica(t *testing.T) {
	store := &fakeStore{catalog: domain.NewCatalog(false, nil)}
	source := &fakeSource{specs: []domain.ServiceSpec{{ID: "a"}, {ID: "b"}}}
	uc := usecase.NewCatalogSyncUseCase(store, source)

	require.NoError(t, uc.EnsureLoaded(context.Background()))

	assert.Len(t, store.upserted, 2)
	assert.Len(t, store.marked, 1)

	store.catalog = domain.NewCatalog(true, nil)
	require.NoError(t, uc.EnsureLoaded(context.Background()))
	assert.Equal(t, 1, source.calls, "a replica that was loaded is not loaded again")
}

func TestCatalogSync_EnsureLoadedFailures(t *testing.T) {
	boom := errors.New("boom")
	notLoaded := domain.NewCatalog(false, nil)
	specs := []domain.ServiceSpec{{ID: "a"}}
	tests := []struct {
		name  string
		store *fakeStore
		src   *fakeSource
		want  string
	}{
		{"the replica cannot be read", &fakeStore{err: boom}, &fakeSource{}, "boom"},
		{"the catalog is unreachable", &fakeStore{catalog: notLoaded}, &fakeSource{err: boom}, "service catalog unreachable: boom"},
		{"a write fails", &fakeStore{catalog: notLoaded, err: boom, failOn: "upsert"}, &fakeSource{specs: specs}, "boom"},
		{"marking fails", &fakeStore{catalog: notLoaded, err: boom, failOn: "mark"}, &fakeSource{specs: specs}, "boom"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := usecase.NewCatalogSyncUseCase(tc.store, tc.src).EnsureLoaded(context.Background())

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			if tc.name != "marking fails" {
				assert.Empty(t, tc.store.marked, "a replica that was not loaded completely is not marked loaded")
			}
		})
	}
}
