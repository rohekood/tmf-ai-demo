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

func (f *fakeRepo) SaveDecomposition(_ context.Context, d domain.Decomposition, build func(domain.Decomposition) *domain.OutboxEvent) (bool, error) {
	f.saved = append(f.saved, d)
	f.events = append(f.events, build(d))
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

	tombstoned  []string
	tombstoneAt time.Time
	marked      []time.Time
	failOn      string // "upsert" or "mark" fails with err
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

func (f *fakeStore) TombstoneAbsentSpecification(_ context.Context, id string, at time.Time) error {
	f.tombstoned, f.tombstoneAt = append(f.tombstoned, id), at
	if f.failOn == "tombstone" {
		return f.err
	}
	return nil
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
	uc := usecase.NewDecompositionUseCase(repo, broadband())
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
	uc := usecase.NewDecompositionUseCase(repo, broadband())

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
	uc := usecase.NewDecompositionUseCase(repo, broadband())

	require.NoError(t, uc.OrderCompleted(context.Background(), evt(`[{"id":"1","offeringId":"PO_UNLINKED"}]`)))

	require.Len(t, repo.saved, 1, "the decomposition is stored for the redelivery check")
	assert.Equal(t, []string{"1"}, repo.saved[0].UnmappedItems)
	require.NotNil(t, repo.events[0])
	assert.NotEqual(t, "cmd.service.order.create", repo.events[0].Topic, "no service order is created")
}

// An order that decomposes to no service item has no service order that will ever report, so the
// decomposition itself reports the fulfilment: evt.service.order.state.changed, completed, with
// nothingToFulfil, for the product order (Order Management records it, so the product can be ended).
func TestOrderCompleted_NothingToDecomposeReportsNothingToFulfil(t *testing.T) {
	for name, items := range map[string]string{
		"no rule":        `[{"id":"1","offeringId":"PO_UNLINKED"}]`,
		"no items":       `[]`,
		"no items given": ``,
	} {
		t.Run(name, func(t *testing.T) {
			repo := &fakeRepo{stored: true}
			uc := usecase.NewDecompositionUseCase(repo, broadband())
			e := evt(items)
			e.Items = []byte(items)

			require.NoError(t, uc.OrderCompleted(context.Background(), e))

			require.NotNil(t, repo.events[0])
			assert.Equal(t, "evt.service.order.state.changed", repo.events[0].Topic)
			assert.Equal(t, domain.OutboxStatusPending, repo.events[0].Status)
			var body struct {
				ServiceOrder struct {
					ID, ExternalID, OrderID, SagaID, CustomerID, State string
					NothingToFulfil                                    bool
					OrderDate, CompletionDate                          time.Time
					Items                                              []json.RawMessage `json:"serviceOrderItem"`
				} `json:"serviceOrder"`
			}
			require.NoError(t, json.Unmarshal(repo.events[0].Payload, &body))
			so := body.ServiceOrder
			assert.Equal(t, repo.saved[0].ID, so.ID, "the id of the decomposition stands for the service order that does not exist")
			assert.Equal(t, e.OrderID, so.ExternalID)
			assert.Equal(t, e.OrderID, so.OrderID)
			assert.Equal(t, "saga", so.SagaID)
			assert.Equal(t, "c", so.CustomerID)
			assert.Equal(t, "completed", so.State)
			assert.True(t, so.NothingToFulfil)
			assert.False(t, so.OrderDate.IsZero())
			assert.True(t, so.CompletionDate.Equal(so.OrderDate))
			assert.NotNil(t, so.Items, "serviceOrderItem is an empty array, not null")
			assert.Empty(t, so.Items)
		})
	}
}

// The same holds for a termination: the delete items of a product whose offering has no
// termination rule decompose to nothing, and the termination order's fulfilment is reported done.
func TestTerminationRequested_NothingToTakeDownReportsNothingToFulfil(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband())

	require.NoError(t, uc.TerminationRequested(context.Background(), evt(
		`[{"id":"1","action":"delete","offeringId":"PO_UNLINKED","originalOrderId":"o-sold","originalItemId":"1"}]`)))

	require.NotNil(t, repo.events[0])
	assert.Equal(t, "evt.service.order.state.changed", repo.events[0].Topic)
	assert.Contains(t, string(repo.events[0].Payload), `"nothingToFulfil":true`)
}

func TestOrderCompleted_RedeliveryIsNotAnError(t *testing.T) {
	repo := &fakeRepo{stored: false}
	uc := usecase.NewDecompositionUseCase(repo, broadband())

	require.NoError(t, uc.OrderCompleted(context.Background(), evt(`[]`)))
}

func TestOrderCompleted_Errors(t *testing.T) {
	uc := usecase.NewDecompositionUseCase(&fakeRepo{}, broadband())

	err := uc.OrderCompleted(context.Background(), domain.OrderCompletedEvent{OrderID: "x"})
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)

	err = uc.OrderCompleted(context.Background(), evt(`"items"`))
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)

	boom := errors.New("db down")
	uc = usecase.NewDecompositionUseCase(&fakeRepo{err: boom}, broadband())
	assert.ErrorIs(t, uc.OrderCompleted(context.Background(), evt(`[]`)), boom)
}

// The replica is the source of the rules: an offering the catalog links decomposes, and the matrix
// rides on the CFS item.
func TestOrderCompleted_UsesTheCatalogRules(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband())

	require.NoError(t, uc.OrderCompleted(context.Background(),
		evt(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE","productConfig":{"Speed":"1000"}}]`)))

	items := repo.saved[0].ServiceOrder.Items
	require.Len(t, items, 2)
	assert.Equal(t, "CFS_HSI", items[0].Service.ServiceSpecification.ID)
	assert.Equal(t, []domain.ServiceCharacteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}}, items[0].Service.ServiceCharacteristic)
}

// Before the replica is loaded nothing can be decomposed, and that must be retried, not
// dead-lettered and not stored as "no rule".
func TestOrderCompleted_ACatalogNotLoadedYetStoresNothingAndFailsTransiently(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, &fakeStore{catalog: domain.NewCatalog(false, nil)})

	err := uc.OrderCompleted(context.Background(), evt(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE"}]`))

	assert.ErrorIs(t, err, domain.ErrCatalogNotLoaded)
	assert.NotErrorIs(t, err, domain.ErrInvalidEvent)
	assert.Empty(t, repo.saved)
}

func TestOrderCompleted_ReplicaFailureIsReturnedForRetry(t *testing.T) {
	boom := errors.New("db down")
	repo := &fakeRepo{}
	uc := usecase.NewDecompositionUseCase(repo, &fakeStore{err: boom})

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

func TestCatalogSync_ResyncUpsertsWhatTheCatalogListsAndLoadsAnUnloadedReplica(t *testing.T) {
	store := &fakeStore{catalog: domain.NewCatalog(false, nil)}
	source := &fakeSource{specs: []domain.ServiceSpec{{ID: "a"}}}
	uc := usecase.NewCatalogSyncUseCase(store, source)

	require.NoError(t, uc.Resync(context.Background()))

	assert.Equal(t, 1, source.calls, "the unloaded replica is loaded by the listing, not listed twice")
	assert.Len(t, store.marked, 1)
	assert.Equal(t, []domain.ServiceSpec{{ID: "a"}}, store.upserted)
}

func TestCatalogSync_ResyncHealsALostUpdate(t *testing.T) {
	old := domain.ServiceSpec{ID: "a", Offerings: []string{"PO_1"}}
	store := &fakeStore{catalog: domain.NewCatalog(true, []domain.ServiceSpec{old})}
	fresh := domain.ServiceSpec{ID: "a", Offerings: []string{"PO_1", "PO_2"}}
	uc := usecase.NewCatalogSyncUseCase(store, &fakeSource{specs: []domain.ServiceSpec{fresh}})

	require.NoError(t, uc.Resync(context.Background()))

	assert.Equal(t, []domain.ServiceSpec{fresh}, store.upserted)
	assert.Empty(t, store.removed)
}

func TestCatalogSync_ResyncTombstonesASpecificationMissingFromTwoConsecutiveListings(t *testing.T) {
	at := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	gone := domain.ServiceSpec{ID: "gone", LastUpdate: at}
	store := &fakeStore{catalog: domain.NewCatalog(true, []domain.ServiceSpec{{ID: "kept"}, gone})}
	source := &fakeSource{specs: []domain.ServiceSpec{{ID: "kept"}}}
	uc := usecase.NewCatalogSyncUseCase(store, source)

	require.NoError(t, uc.Resync(context.Background()))
	assert.Empty(t, store.tombstoned, "one listing without it proves nothing (a page may have shifted)")

	require.NoError(t, uc.Resync(context.Background()))
	assert.Equal(t, []string{"gone"}, store.tombstoned, "a resync tombstone, not an authoritative delete")
	assert.Empty(t, store.removed)
	assert.Equal(t, at, store.tombstoneAt, "the tombstone is at the replica's own lastUpdate: a newer event still wins")
}

func TestCatalogSync_ResyncForgetsASpecificationThatReappears(t *testing.T) {
	store := &fakeStore{catalog: domain.NewCatalog(true, []domain.ServiceSpec{{ID: "a"}, {ID: "b"}})}
	source := &fakeSource{specs: []domain.ServiceSpec{{ID: "a"}}}
	uc := usecase.NewCatalogSyncUseCase(store, source)

	require.NoError(t, uc.Resync(context.Background()))
	source.specs = []domain.ServiceSpec{{ID: "a"}, {ID: "b"}}
	require.NoError(t, uc.Resync(context.Background()))
	source.specs = []domain.ServiceSpec{{ID: "a"}}
	require.NoError(t, uc.Resync(context.Background()))

	assert.Empty(t, store.tombstoned, "the absences were not consecutive")
}

func TestCatalogSync_ResyncNeverTombstonesOnAnEmptyListing(t *testing.T) {
	store := &fakeStore{catalog: domain.NewCatalog(true, []domain.ServiceSpec{{ID: "a"}})}
	uc := usecase.NewCatalogSyncUseCase(store, &fakeSource{})

	require.NoError(t, uc.Resync(context.Background()))
	require.NoError(t, uc.Resync(context.Background()))
	require.NoError(t, uc.Resync(context.Background()))

	assert.Empty(t, store.tombstoned, "an empty listing is more likely a broken catalog than an emptied one")
}

func TestCatalogSync_ResyncFailures(t *testing.T) {
	boom := errors.New("boom")
	loaded := domain.NewCatalog(true, []domain.ServiceSpec{{ID: "gone"}})
	one := []domain.ServiceSpec{{ID: "a"}}
	tests := []struct {
		name  string
		store *fakeStore
		src   *fakeSource
		runs  int
	}{
		{"the replica cannot be read", &fakeStore{err: boom}, &fakeSource{}, 1},
		{"the catalog is unreachable", &fakeStore{catalog: loaded}, &fakeSource{err: boom}, 1},
		{"a write fails", &fakeStore{catalog: loaded, err: boom, failOn: "upsert"}, &fakeSource{specs: one}, 1},
		{"a tombstone fails", &fakeStore{catalog: loaded, err: boom, failOn: "tombstone"}, &fakeSource{specs: one}, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uc := usecase.NewCatalogSyncUseCase(tc.store, tc.src)
			var err error
			for i := 0; i < tc.runs; i++ {
				err = uc.Resync(context.Background())
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), "boom")
		})
	}
}

func TestTerminationRequested_QueuesAServiceOrderOfDeleteItems(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband())

	err := uc.TerminationRequested(context.Background(), evt(
		`[{"id":"1","action":"delete","offeringId":"PO_FIBER_1G_BUNDLE","originalOrderId":"o-sold","originalItemId":"item-7"}]`))

	require.NoError(t, err)
	require.Len(t, repo.events, 1)
	require.NotNil(t, repo.events[0])
	assert.Equal(t, "cmd.service.order.create", repo.events[0].Topic)
	var so struct {
		Items []struct {
			Action     string
			Terminates struct{ OrderID, ItemID string }
		} `json:"serviceOrderItem"`
	}
	require.NoError(t, json.Unmarshal(repo.events[0].Payload, &so))
	require.Len(t, so.Items, 2)
	assert.Equal(t, "delete", so.Items[0].Action)
	assert.Equal(t, "o-sold", so.Items[0].Terminates.OrderID)
	assert.Equal(t, "item-7.1", so.Items[0].Terminates.ItemID)

	assert.ErrorIs(t, uc.TerminationRequested(context.Background(), domain.OrderCompletedEvent{OrderID: "x"}), domain.ErrInvalidEvent)
}

// The customer id is stored and matched in its canonical form (PERSONAL_DATA.md s.4.13), so the erase
// and the audit redaction find it.
func TestOrderCompleted_StoresTheCanonicalCustomerId(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, broadband())
	e := evt(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE"}]`)
	e.CustomerID = "{3F2504E0-4F89-41D3-9A0C-0305E82C3301}"

	require.NoError(t, uc.OrderCompleted(context.Background(), e))

	assert.Equal(t, "3f2504e0-4f89-41d3-9a0c-0305e82c3301", repo.saved[0].CustomerID)
	assert.Equal(t, "3f2504e0-4f89-41d3-9a0c-0305e82c3301", repo.saved[0].ServiceOrder.CustomerID)
}
