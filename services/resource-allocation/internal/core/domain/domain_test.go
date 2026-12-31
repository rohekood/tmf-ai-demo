package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/core/domain"
)

var now = time.Date(2026, 12, 28, 9, 0, 0, 0, time.FixedZone("EET", 2*3600))

func item(id, spec string) domain.ItemRequest {
	return domain.ItemRequest{ID: id, Action: "add", SpecificationID: spec}
}

func TestOrderRequest_Validate(t *testing.T) {
	ok := domain.OrderRequest{ExternalID: "rfs-1", Items: []domain.ItemRequest{item("a", "RS_PORT"), {SpecificationID: "RS_VLAN"}}}
	require.NoError(t, ok.Validate(), "an item without id or action is valid")

	many := make([]domain.ItemRequest, 21)
	for i := range many {
		many[i] = domain.ItemRequest{SpecificationID: "RS_PORT"}
	}
	for name, tc := range map[string]struct {
		req  domain.OrderRequest
		want string
	}{
		"no external id":       {domain.OrderRequest{Items: ok.Items}, "externalId is required"},
		"long external id":     {domain.OrderRequest{ExternalID: strings.Repeat("x", 129), Items: ok.Items}, "externalId is required"},
		"no items":             {domain.OrderRequest{ExternalID: "x"}, "1 to 20 order items"},
		"too many items":       {domain.OrderRequest{ExternalID: "x", Items: many}, "1 to 20 order items"},
		"long item id":         {domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{item(strings.Repeat("i", 65), "RS_PORT")}}, "item id is at most 64"},
		"duplicate item id":    {domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{item("a", "RS_PORT"), item("a", "RS_VLAN")}}, `"a" is used twice`},
		"positional collision": {domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{item("2", "RS_PORT"), {SpecificationID: "RS_VLAN"}}}, `"2" is used twice`},
		"unknown action":       {domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{{ID: "a", Action: "delete", SpecificationID: "RS_PORT"}}}, `action "delete" is not supported`},
		"no specification":     {domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{{ID: "a"}}}, "needs a resourceSpecification id"},
		"long specification":   {domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{item("a", strings.Repeat("s", 65))}}, "needs a resourceSpecification id"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.req.Validate()
			require.ErrorIs(t, err, domain.ErrInvalidRequest)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestNewOrder_BuildsACompletedUnallocatedOrder(t *testing.T) {
	o := domain.NewOrder(domain.OrderRequest{ExternalID: "rfs-1", Items: []domain.ItemRequest{item("a", "RS_PORT"), {SpecificationID: "RS_VLAN"}}}, now)

	assert.True(t, domain.IsCanonicalUUID(o.ID))
	assert.Equal(t, "rfs-1", o.ExternalID)
	assert.Equal(t, domain.StateCompleted, o.State)
	assert.Equal(t, now.UTC(), o.CreatedAt)
	assert.Equal(t, time.UTC, o.CreatedAt.Location())
	require.NotNil(t, o.CompletedAt)
	require.Len(t, o.Items, 2)
	assert.Equal(t, "a", o.Items[0].ID)
	assert.Equal(t, "2", o.Items[1].ID, "an item without id gets its position")
	assert.Equal(t, domain.ActionAdd, o.Items[1].Action, "an item without action means add")
	assert.NotEqual(t, o.Items[0].UID, o.Items[1].UID)
	assert.Equal(t, domain.StateCompleted, o.Items[0].State)
	assert.Nil(t, o.Items[0].Resource)
}

// The item UID is the reservation key in the network inventory: it must be the same on every
// attempt at the same order, and differ between items and between orders.
func TestNewOrder_ItemUIDIsStableAcrossAttempts(t *testing.T) {
	req := domain.OrderRequest{ExternalID: "rfs-1", Items: []domain.ItemRequest{item("a", "RS_PORT"), item("b", "RS_PORT")}}
	first, again := domain.NewOrder(req, now), domain.NewOrder(req, now.Add(time.Hour))

	assert.Equal(t, first.Items[0].UID, again.Items[0].UID)
	assert.Equal(t, first.Items[1].UID, again.Items[1].UID)
	assert.NotEqual(t, first.ID, again.ID, "the order itself is new each attempt")
	assert.True(t, domain.IsCanonicalUUID(first.Items[0].UID))
	assert.Equal(t, domain.ItemUID("rfs-1", "a"), first.Items[0].UID)

	other := domain.NewOrder(domain.OrderRequest{ExternalID: "rfs-2", Items: req.Items}, now)
	assert.NotEqual(t, first.Items[0].UID, other.Items[0].UID, "another order, another key")
	// The separator keeps ("ab", "c") and ("a", "bc") apart.
	assert.NotEqual(t, domain.ItemUID("ab", "c"), domain.ItemUID("a", "bc"))
}

func TestReserveRequest_Validate(t *testing.T) {
	ok := domain.ReserveRequest{Key: "k", SpecificationID: "RS_PORT", Reference: "rfs-1"}
	require.NoError(t, ok.Validate())
	require.NoError(t, domain.ReserveRequest{Key: "k", SpecificationID: "RS_PORT"}.Validate(), "the reference is optional")

	for name, tc := range map[string]struct {
		mutate func(r *domain.ReserveRequest)
		want   string
	}{
		"no key":             {func(r *domain.ReserveRequest) { r.Key = "" }, "needs a key"},
		"long key":           {func(r *domain.ReserveRequest) { r.Key = strings.Repeat("k", 129) }, "needs a key"},
		"no specification":   {func(r *domain.ReserveRequest) { r.SpecificationID = "" }, "specification id"},
		"long specification": {func(r *domain.ReserveRequest) { r.SpecificationID = strings.Repeat("s", 65) }, "specification id"},
		"long reference":     {func(r *domain.ReserveRequest) { r.Reference = strings.Repeat("r", 129) }, "reference"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ok
			tc.mutate(&r)
			err := r.Validate()
			require.ErrorIs(t, err, domain.ErrInvalidRequest)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestOrder_FailAndCancel(t *testing.T) {
	req := domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{item("a", "RS_PORT"), item("b", "RS_VLAN")}}

	failed := domain.NewOrder(req, now)
	failed.Items[0].Resource = &domain.Allocation{ID: "p", Value: "v"}
	failed.Fail(1, domain.ExhaustedReason("RS_VLAN"), now.Add(time.Minute))
	assert.Equal(t, domain.StateFailed, failed.State)
	assert.Equal(t, "no free resource of RS_VLAN in the pool", failed.Reason)
	assert.Nil(t, failed.CompletedAt)
	assert.Equal(t, now.Add(time.Minute).UTC(), failed.UpdatedAt)
	for _, it := range failed.Items {
		assert.Equal(t, domain.StateFailed, it.State)
		assert.Nil(t, it.Resource, "a failed order holds nothing")
	}
	assert.Empty(t, failed.Items[0].Reason)
	assert.Equal(t, failed.Reason, failed.Items[1].Reason, "the reason sits on the item that found its pool empty")

	done := domain.NewOrder(req, now)
	done.Items[0].Resource = &domain.Allocation{ID: "p", Value: "v"}
	done.Cancel("customer cancelled", now.Add(time.Hour))
	assert.Equal(t, domain.StateCancelled, done.State)
	assert.Equal(t, "customer cancelled", done.CancellationReason)
	require.NotNil(t, done.CancelledAt)
	assert.Equal(t, now.Add(time.Hour).UTC(), *done.CancelledAt)
	assert.Equal(t, domain.StateCancelled, done.Items[1].State)
	assert.Equal(t, "v", done.Items[0].Resource.Value, "the allocation stays as history")
}

func TestPool_Available(t *testing.T) {
	assert.Equal(t, 5, domain.Pool{Total: 8, Allocated: 3}.Available())
}

func TestCancelRequest_Validate(t *testing.T) {
	id := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	require.NoError(t, domain.CancelRequest{Order: domain.OrderRef{ID: id}}.Validate())
	require.NoError(t, domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}, Reason: "why"}.Validate())

	for name, tc := range map[string]struct {
		req  domain.CancelRequest
		want string
	}{
		"neither":          {domain.CancelRequest{}, "exactly one of id and externalId"},
		"both":             {domain.CancelRequest{Order: domain.OrderRef{ID: id, ExternalID: "x"}}, "exactly one of id and externalId"},
		"upper-case id":    {domain.CancelRequest{Order: domain.OrderRef{ID: strings.ToUpper(id)}}, "canonical UUID"},
		"not a uuid":       {domain.CancelRequest{Order: domain.OrderRef{ID: "nope"}}, "canonical UUID"},
		"long external id": {domain.CancelRequest{Order: domain.OrderRef{ExternalID: strings.Repeat("x", 129)}}, "externalId is at most 128"},
		"long reason":      {domain.CancelRequest{Order: domain.OrderRef{ID: id}, Reason: strings.Repeat("r", 257)}, "cancellationReason is at most 256"},
		"item without id":  {domain.CancelRequest{Order: domain.OrderRef{ID: id}, Items: []domain.ItemRelease{{}}}, "needs an id"},
		"long item id":     {domain.CancelRequest{Order: domain.OrderRef{ID: id}, Items: []domain.ItemRelease{{ID: strings.Repeat("i", 65)}}}, "at most 64"},
		"item twice":       {domain.CancelRequest{Order: domain.OrderRef{ID: id}, Items: []domain.ItemRelease{{ID: "a"}, {ID: "a", Action: "delete"}}}, "named twice"},
		"item add action":  {domain.CancelRequest{Order: domain.OrderRef{ID: id}, Items: []domain.ItemRelease{{ID: "a", Action: "add"}}}, `action "add" is not supported (only "delete")`},
		"too many items":   {domain.CancelRequest{Order: domain.OrderRef{ID: id}, Items: make21()}, "1 to 20"},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.req.Validate()
			require.ErrorIs(t, err, domain.ErrInvalidRequest)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func make21() []domain.ItemRelease {
	out := make([]domain.ItemRelease, 21)
	for i := range out {
		out[i] = domain.ItemRelease{ID: strings.Repeat("x", i+1)}
	}
	return out
}

func TestCancelRequest_ValidateItems(t *testing.T) {
	id := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	req := domain.CancelRequest{Order: domain.OrderRef{ID: id}, Items: []domain.ItemRelease{{ID: "a"}, {ID: "b", Action: domain.ActionDelete}}}
	require.NoError(t, req.Validate(), "an item without action means delete")
	assert.Equal(t, []string{"a", "b"}, req.ItemIDs())
	assert.Empty(t, domain.CancelRequest{Order: domain.OrderRef{ID: id}}.ItemIDs(), "no item named: the whole order")
}

func releaseOrder() domain.Order {
	o := domain.NewOrder(domain.OrderRequest{ExternalID: "x", Items: []domain.ItemRequest{item("a", "RS_PORT"), item("b", "RS_VLAN"), item("c", "RS_ONT")}}, now)
	for i := range o.Items {
		o.Items[i].Resource = &domain.Allocation{ID: "p" + o.Items[i].ID, Value: "v" + o.Items[i].ID}
	}
	return o
}

func TestOrder_ReleaseOneItemKeepsTheOrderCompleted(t *testing.T) {
	o := releaseOrder()
	at := now.Add(time.Hour)

	released := o.Release([]string{"b"}, "moved", at)

	require.Len(t, released, 1)
	assert.Equal(t, "b", released[0].ID)
	assert.Equal(t, domain.StateCancelled, released[0].State)
	assert.Equal(t, "moved", released[0].CancellationReason)
	require.NotNil(t, released[0].CancelledAt)
	assert.Equal(t, at.UTC(), *released[0].CancelledAt)
	assert.Equal(t, "vb", released[0].Resource.Value, "the allocation stays as history")
	assert.Equal(t, domain.StateCompleted, o.State, "other items still hold their resources")
	assert.Nil(t, o.CancelledAt)
	assert.Empty(t, o.CancellationReason)
	assert.Equal(t, at.UTC(), o.UpdatedAt)
	assert.Equal(t, []string{domain.StateCompleted, domain.StateCancelled, domain.StateCompleted}, []string{o.Items[0].State, o.Items[1].State, o.Items[2].State})
	assert.True(t, o.HasItem("a"))
	assert.False(t, o.HasItem("zzz"))
}

func TestOrder_ReleaseTheLastLiveItemCancelsTheOrder(t *testing.T) {
	o := releaseOrder()
	require.Len(t, o.Release([]string{"a", "b"}, "", now), 2)
	require.Equal(t, domain.StateCompleted, o.State)

	released := o.Release([]string{"c"}, "done", now.Add(time.Minute))

	require.Len(t, released, 1)
	assert.Equal(t, domain.StateCancelled, o.State)
	assert.Equal(t, "done", o.CancellationReason)
	require.NotNil(t, o.CancelledAt)
	assert.Equal(t, now.Add(time.Minute).UTC(), *o.CancelledAt)
}

func TestOrder_ReleaseIsIdempotent(t *testing.T) {
	o := releaseOrder()
	require.Len(t, o.Release([]string{"b"}, "first", now), 1)
	before := o

	assert.Empty(t, o.Release([]string{"b"}, "again", now.Add(time.Hour)), "a released item releases nothing more")
	assert.Equal(t, before.UpdatedAt, o.UpdatedAt)
	assert.Equal(t, "first", o.Items[1].CancellationReason)
	assert.Empty(t, o.Release([]string{"nope"}, "", now), "an unknown item releases nothing")

	// A whole-order cancellation after a partial one releases only what is still held.
	rest := o.Cancel("all", now.Add(time.Hour))
	require.Len(t, rest, 2)
	assert.Equal(t, "first", o.Items[1].CancellationReason, "an earlier release keeps its own reason")
	assert.Equal(t, domain.StateCancelled, o.State)
	assert.Empty(t, o.Cancel("again", now.Add(2*time.Hour)))
	assert.Equal(t, "all", o.CancellationReason)
}

func TestIsCanonicalUUID(t *testing.T) {
	assert.True(t, domain.IsCanonicalUUID("7c9e6679-7425-40de-944b-e07fc1f90ae7"))
	for _, s := range []string{"", "7C9E6679-7425-40DE-944B-E07FC1F90AE7", "7c9e6679742540de944be07fc1f90ae7",
		"{7c9e6679-7425-40de-944b-e07fc1f90ae7}", "urn:uuid:7c9e6679-7425-40de-944b-e07fc1f90ae7"} {
		assert.False(t, domain.IsCanonicalUUID(s), s)
	}
}

func TestPool_LowAtTheThreshold(t *testing.T) {
	assert.Equal(t, 20, domain.LowCapacityPercent)
	for name, tc := range map[string]struct {
		p   domain.Pool
		low bool
	}{
		"plenty":               {domain.Pool{Total: 8, Allocated: 3}, false},
		"just above 20% free":  {domain.Pool{Total: 10, Allocated: 7}, false}, // 3 free = 30%
		"exactly 20% free":     {domain.Pool{Total: 10, Allocated: 8}, true},
		"one of eight free":    {domain.Pool{Total: 8, Allocated: 7}, true}, // 12.5%
		"two of eight free":    {domain.Pool{Total: 8, Allocated: 6}, false},
		"none free":            {domain.Pool{Total: 8, Allocated: 8}, true},
		"empty (all retired)":  {domain.Pool{Total: 0, Retired: 8}, true},
		"retired is not stock": {domain.Pool{Total: 5, Allocated: 4, Retired: 100}, true},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.low, tc.p.Low()) })
	}
}

func TestPoolResource_Retired(t *testing.T) {
	assert.False(t, domain.PoolResource{}.Retired())
	assert.True(t, domain.PoolResource{RetiredAt: &now}.Retired())
}

func TestValidateResourceValue(t *testing.T) {
	v, err := domain.ValidateResourceValue("  OLT-02/1/1 ")
	require.NoError(t, err)
	assert.Equal(t, "OLT-02/1/1", v, "trimmed")
	_, err = domain.ValidateResourceValue(strings.Repeat("é", 128))
	require.NoError(t, err, "128 characters, not bytes")

	for name, in := range map[string]string{
		"empty": "", "blank": " \t ", "long": strings.Repeat("x", 129), "control": "a\nb",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := domain.ValidateResourceValue(in)
			assert.ErrorIs(t, err, domain.ErrInvalidRequest)
		})
	}
}

func TestPoolResourceFilter_Validate(t *testing.T) {
	for _, s := range []string{"", "free", "allocated", "retired"} {
		assert.NoError(t, domain.PoolResourceFilter{State: s}.Validate(), s)
	}
	err := domain.PoolResourceFilter{State: "broken"}.Validate()
	require.ErrorIs(t, err, domain.ErrInvalidRequest)
	assert.ErrorContains(t, err, "state must be")
}

func TestCheckoutPlan_IsWhatAnAccessServiceTakes(t *testing.T) {
	assert.Equal(t, []string{"RS_PORT", "RS_VLAN", "RS_ONT"}, domain.CheckoutPlan)
}

func TestCheckCapacity(t *testing.T) {
	pool := func(spec string, total, allocated int) domain.Pool {
		return domain.Pool{SpecificationID: spec, Total: total, Allocated: allocated}
	}
	assert.True(t, domain.CheckCapacity([]domain.Pool{pool("RS_PORT", 1, 0), pool("RS_VLAN", 2, 1), pool("RS_ONT", 8, 0)}).Granted())

	v := domain.CheckCapacity([]domain.Pool{pool("RS_PORT", 1, 1), pool("RS_VLAN", 2, 1), pool("RS_ONT", 0, 0)})
	assert.False(t, v.Granted())
	assert.Equal(t, []string{"RS_PORT", "RS_ONT"}, v.Short)

	assert.Equal(t, []string{"RS_PORT", "RS_VLAN", "RS_ONT"}, domain.CheckCapacity(nil).Short, "a missing pool is short")
}

func TestSpecificationForResourceType(t *testing.T) {
	for typ, want := range map[string]string{"OLT_PORT": "RS_PORT", "GPON_PORT": "RS_PORT"} {
		got, ok := domain.SpecificationForResourceType(typ)
		assert.True(t, ok, typ)
		assert.Equal(t, want, got, typ)
	}
	for _, typ := range []string{"", "olt_port", "VLAN", "RS_PORT"} {
		_, ok := domain.SpecificationForResourceType(typ)
		assert.False(t, ok, typ)
	}
}

func TestCapacityOf(t *testing.T) {
	assert.Equal(t, domain.Capacity{Total: 8, Used: 3, Reserved: 0, Free: 5},
		domain.CapacityOf(domain.Pool{Total: 8, Allocated: 3, Retired: 2}))
	assert.Equal(t, domain.Capacity{}, domain.CapacityOf(domain.Pool{}))
}
