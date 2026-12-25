package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

// storedWithRequests stores a two-RFS order and the requests that PlanResourceRequests makes of it.
func storedWithRequests(t *testing.T, f fixture) (domain.Order, []domain.ResourceRequest) {
	t.Helper()
	r := request("ext-1")
	r.Items = append(r.Items, domain.ItemRequest{ID: "i1.3", SpecificationID: "RFS_GPON"})
	o, _ := create(t, f.repo, f.run, domain.NewOrder(r, t0))
	reqs := domain.PlanResourceRequests(o, t0)
	require.Len(t, reqs, 2)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.CreateRequests(ctx, reqs) }))
	return o, reqs
}

func TestRequests_RoundTripInItemOrder(t *testing.T) {
	f := newFixture(t)
	o, reqs := storedWithRequests(t, f)

	got, err := f.repo.ListRequests(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Equal(t, reqs, got)

	one, err := f.repo.FindRequest(context.Background(), reqs[1].ExternalID)
	require.NoError(t, err)
	assert.Equal(t, reqs[1], one)
	assert.Equal(t, []string{"RS_PORT", "RS_VLAN", "RS_ONT"}, one.Specifications)

	_, err = f.repo.FindRequest(context.Background(), "nobody")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	none, err := f.repo.ListRequests(context.Background(), "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11")
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestSaveRequest_StoresStateAndReason(t *testing.T) {
	f := newFixture(t)
	_, reqs := storedWithRequests(t, f)
	later := t0.Add(time.Minute)
	reqs[0].State, reqs[0].Reason, reqs[0].UpdatedAt = domain.RequestFailed, "empty", later

	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveRequest(ctx, reqs[0]) }))

	got, err := f.repo.FindRequest(context.Background(), reqs[0].ExternalID)
	require.NoError(t, err)
	assert.Equal(t, reqs[0], got)

	missing := reqs[0]
	missing.ExternalID = "nobody"
	err = f.run(func(ctx context.Context) error { return f.repo.SaveRequest(ctx, missing) })
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestRequests_TheDatabaseRefusesWhatTheModelForbids(t *testing.T) {
	f := newFixture(t)
	o, reqs := storedWithRequests(t, f)
	for name, mutate := range map[string]func(domain.ResourceRequest) domain.ResourceRequest{
		"a second request for an item": func(r domain.ResourceRequest) domain.ResourceRequest { r.ExternalID = "other"; return r },
		"a request for no item": func(r domain.ResourceRequest) domain.ResourceRequest {
			r.ExternalID, r.ItemID = "other", "i9.9"
			return r
		},
		"an unknown state": func(r domain.ResourceRequest) domain.ResourceRequest {
			r.ExternalID, r.ItemID, r.State = "other", "i1.1", "weird"
			return r
		},
		"the same external id": func(r domain.ResourceRequest) domain.ResourceRequest { r.ItemID = "i1.1"; return r },
	} {
		t.Run(name, func(t *testing.T) {
			bad := mutate(reqs[0])
			assert.Error(t, f.run(func(ctx context.Context) error { return f.repo.CreateRequests(ctx, []domain.ResourceRequest{bad}) }))
		})
	}
	got, err := f.repo.ListRequests(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Len(t, got, 2)
}

func TestRequests_AreAudited(t *testing.T) {
	f := newFixture(t)
	_, reqs := storedWithRequests(t, f)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.SaveRequest(ctx, reqs[0]) }))

	var n int64
	require.NoError(t, f.db.Table("audit.logged_actions").Where("table_name = ?", "resource_requests").Count(&n).Error)
	assert.EqualValues(t, 3, n, "two inserts and an update")
}

func TestRequests_WritesNeedATransactionAndReportFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	_, reqs := storedWithRequests(t, f)

	assert.ErrorIs(t, f.repo.CreateRequests(ctx, reqs), repository.ErrNoTransaction)
	assert.ErrorIs(t, f.repo.SaveRequest(ctx, reqs[0]), repository.ErrNoTransaction)

	t.Run("read failures", func(t *testing.T) {
		boom := failOn(f.db, "query", "resource_requests")
		_, err := f.repo.FindRequest(ctx, reqs[0].ExternalID)
		assert.ErrorIs(t, err, boom)
		_, err = f.repo.ListRequests(ctx, reqs[0].ServiceOrderID)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("update failure", func(t *testing.T) {
		boom := failOn(f.db, "update", "resource_requests")
		err := f.run(func(ctx context.Context) error { return f.repo.SaveRequest(ctx, reqs[0]) })
		assert.ErrorIs(t, err, boom)
	})
}

func TestRequests_AStoredSpecificationListThatIsNotJSONStringsIsAnError(t *testing.T) {
	f := newFixture(t)
	_, reqs := storedWithRequests(t, f)
	require.NoError(t, f.db.Exec(`UPDATE resource_requests SET specifications = '{"a":1}'::jsonb WHERE external_id = ?`, reqs[0].ExternalID).Error)

	_, err := f.repo.FindRequest(context.Background(), reqs[0].ExternalID)
	assert.Error(t, err)
	_, err = f.repo.ListRequests(context.Background(), reqs[0].ServiceOrderID)
	assert.Error(t, err)
}
