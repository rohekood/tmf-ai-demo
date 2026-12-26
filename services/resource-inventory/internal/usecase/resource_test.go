package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-inventory/internal/core/domain"
)

var fixed = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fakeRepo struct {
	created   []domain.Resource
	released  []domain.Resource
	releaseID string
	releaseAt time.Time
	releases  int
	err       error
	got       domain.Resource
	gotID     string
	list      []domain.Resource
	filter    domain.Filter
	offset    int
	limit     int
	total     int
	activated []string
	activeAt  time.Time
}

func (f *fakeRepo) ActivateResources(_ context.Context, externalID string, at time.Time) error {
	f.activated = append(f.activated, externalID)
	f.activeAt = at
	return f.err
}

func (f *fakeRepo) CreateResources(_ context.Context, r []domain.Resource) error {
	f.created = r
	return f.err
}

func (f *fakeRepo) ReleaseResources(_ context.Context, id string, r []domain.Resource, at time.Time) error {
	f.releases++
	f.releaseID, f.released, f.releaseAt = id, r, at
	return f.err
}

func (f *fakeRepo) GetResource(_ context.Context, id string) (domain.Resource, error) {
	f.gotID = id
	return f.got, f.err
}

func (f *fakeRepo) ListResources(_ context.Context, flt domain.Filter, offset, limit int) ([]domain.Resource, int, error) {
	f.filter, f.offset, f.limit = flt, offset, limit
	return f.list, f.total, f.err
}

func newUC(repo *fakeRepo) *resourceUseCase {
	uc := NewResourceUseCase(repo).(*resourceUseCase)
	uc.now = func() time.Time { return fixed }
	return uc
}

func event(orderID string) domain.ResourceOrderEvent {
	return domain.ResourceOrderEvent{ResourceOrderID: orderID, ExternalID: "so:1", Items: []domain.OrderItem{
		{ID: "1", Action: "add", ResourceID: "p1", ResourceName: "OLT-01/1/1", SpecificationID: "RS_PORT"},
	}}
}

func TestResourceOrderCompleted_RecordsReservedResources(t *testing.T) {
	repo := &fakeRepo{}
	id := uuid.NewString()

	require.NoError(t, newUC(repo).ResourceOrderCompleted(context.Background(), event(id)))

	require.Len(t, repo.created, 1)
	assert.Equal(t, "reserved", repo.created[0].State)
	assert.Equal(t, id, repo.created[0].ResourceOrderID)
	assert.Equal(t, fixed, repo.created[0].CreatedAt)
	assert.Zero(t, repo.releases)
}

func TestResourceOrderCompleted_Failures(t *testing.T) {
	t.Run("order id is not a uuid: nothing is stored", func(t *testing.T) {
		repo := &fakeRepo{}
		err := newUC(repo).ResourceOrderCompleted(context.Background(), event("ro-1"))
		assert.ErrorIs(t, err, domain.ErrInvalidEvent)
		assert.Nil(t, repo.created)
	})
	t.Run("an item cannot be recorded: nothing is stored", func(t *testing.T) {
		repo := &fakeRepo{}
		evt := event(uuid.NewString())
		evt.Items[0].ResourceID = ""
		err := newUC(repo).ResourceOrderCompleted(context.Background(), evt)
		assert.ErrorIs(t, err, domain.ErrInvalidEvent)
		assert.Nil(t, repo.created)
	})
	t.Run("repository failure is returned", func(t *testing.T) {
		boom := errors.New("db down")
		err := newUC(&fakeRepo{err: boom}).ResourceOrderCompleted(context.Background(), event(uuid.NewString()))
		assert.ErrorIs(t, err, boom)
	})
}

func TestResourceOrderCancelled_ReleasesTheOrdersResources(t *testing.T) {
	repo := &fakeRepo{}
	id := uuid.NewString()

	require.NoError(t, newUC(repo).ResourceOrderCancelled(context.Background(), event(id)))

	assert.Equal(t, 1, repo.releases)
	assert.Equal(t, id, repo.releaseID)
	assert.Equal(t, fixed, repo.releaseAt)
	require.Len(t, repo.released, 1)
	assert.Equal(t, "retired", repo.released[0].State)
	require.NotNil(t, repo.released[0].RetiredAt)
	assert.Equal(t, fixed, *repo.released[0].RetiredAt)
	assert.Nil(t, repo.created)
}

func TestResourceOrderCancelled_Failures(t *testing.T) {
	t.Run("order id is not a uuid", func(t *testing.T) {
		repo := &fakeRepo{}
		assert.ErrorIs(t, newUC(repo).ResourceOrderCancelled(context.Background(), event("x")), domain.ErrInvalidEvent)
		assert.Zero(t, repo.releases)
	})
	t.Run("an item cannot be recorded", func(t *testing.T) {
		repo := &fakeRepo{}
		evt := event(uuid.NewString())
		evt.Items[0].ID = ""
		assert.ErrorIs(t, newUC(repo).ResourceOrderCancelled(context.Background(), evt), domain.ErrInvalidEvent)
		assert.Zero(t, repo.releases)
	})
	t.Run("repository failure is returned", func(t *testing.T) {
		boom := errors.New("db down")
		assert.ErrorIs(t, newUC(&fakeRepo{err: boom}).ResourceOrderCancelled(context.Background(), event(uuid.NewString())), boom)
	})
}

func TestGetResource(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{got: domain.Resource{ID: id}}
	got, err := newUC(repo).GetResource(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, id, got.ID)
	assert.Equal(t, id, repo.gotID)

	repo = &fakeRepo{}
	_, err = newUC(repo).GetResource(context.Background(), "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, repo.gotID, "a malformed id never reaches the database")
}

func TestListResources_PassesTheFilterAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []domain.Resource{{ID: "a"}}, total: 7}
	f := domain.Filter{State: "reserved", Name: "n"}

	got, total, err := newUC(repo).ListResources(context.Background(), f, 5, 10)

	require.NoError(t, err)
	assert.Equal(t, []domain.Resource{{ID: "a"}}, got)
	assert.Equal(t, 7, total)
	assert.Equal(t, f, repo.filter)
	assert.Equal(t, 5, repo.offset)
	assert.Equal(t, 10, repo.limit)
}

func TestServiceActivationCompleted_PutsTheItemsResourcesInService(t *testing.T) {
	repo := &fakeRepo{}

	err := newUC(repo).ServiceActivationCompleted(context.Background(), domain.ServiceActivationEvent{ExternalID: "so:1", State: "completed"})

	require.NoError(t, err)
	assert.Equal(t, []string{"so:1"}, repo.activated)
	assert.Equal(t, fixed, repo.activeAt)
	assert.Nil(t, repo.created)
	assert.Zero(t, repo.releases)
}

func TestServiceActivationCompleted_Failures(t *testing.T) {
	for name, evt := range map[string]domain.ServiceActivationEvent{
		"no externalId": {State: "completed"},
		"not completed": {ExternalID: "so:1", State: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := &fakeRepo{}
			assert.ErrorIs(t, newUC(repo).ServiceActivationCompleted(context.Background(), evt), domain.ErrInvalidEvent)
			assert.Empty(t, repo.activated)
		})
	}
	t.Run("repository failure is returned", func(t *testing.T) {
		boom := errors.New("db down")
		err := newUC(&fakeRepo{err: boom}).ServiceActivationCompleted(context.Background(), domain.ServiceActivationEvent{ExternalID: "so:1", State: "completed"})
		assert.ErrorIs(t, err, boom)
	})
}
