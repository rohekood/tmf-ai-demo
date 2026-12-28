package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
)

var now = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

func validRequest() domain.OrderRequest {
	return domain.OrderRequest{
		ExternalID: "ord-1", OrderID: "ord-1", SagaID: "saga-1", CustomerID: "cust-1",
		Items: []domain.ItemRequest{
			{
				ID: "i1.1", Action: "add", ProductOrderItemID: "i1", OfferingID: "PO_FIBER",
				SpecificationID: "CFS_HSI", SpecificationType: "CustomerFacingServiceSpecification",
				Characteristics: []domain.Characteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}},
				Relationships:   []domain.Relationship{{Type: "reliesOn", ItemID: "i1.2"}},
			},
			{ID: "i1.2", ProductOrderItemID: "i1", SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification"},
		},
	}
}

func TestOrderRequestValidate(t *testing.T) {
	require.NoError(t, validRequest().Validate())

	long := func(n int) string { return strings.Repeat("x", n) }
	cases := map[string]func(r *domain.OrderRequest){
		"no external id":           func(r *domain.OrderRequest) { r.ExternalID = "" },
		"external id too long":     func(r *domain.OrderRequest) { r.ExternalID = long(129) },
		"order id too long":        func(r *domain.OrderRequest) { r.OrderID = long(129) },
		"saga id too long":         func(r *domain.OrderRequest) { r.SagaID = long(129) },
		"customer id too long":     func(r *domain.OrderRequest) { r.CustomerID = long(129) },
		"no items":                 func(r *domain.OrderRequest) { r.Items = nil },
		"too many items":           func(r *domain.OrderRequest) { r.Items = make([]domain.ItemRequest, 51) },
		"item without id":          func(r *domain.OrderRequest) { r.Items[0].ID = "" },
		"item id too long":         func(r *domain.OrderRequest) { r.Items[0].ID = long(129) },
		"duplicate item id":        func(r *domain.OrderRequest) { r.Items[0].Relationships, r.Items[1].ID = nil, "i1.1" },
		"unsupported action":       func(r *domain.OrderRequest) { r.Items[0].Action = "update" },
		"an add that terminates":   func(r *domain.OrderRequest) { r.Items[0].Terminates = &domain.Target{OrderID: "o", ItemID: "i"} },
		"a delete that names none": func(r *domain.OrderRequest) { r.Items[0].Action, r.Items[1].Action = "delete", "delete" },
		"adds mixed with deletes": func(r *domain.OrderRequest) {
			r.Items[0].Action, r.Items[0].Terminates = "delete", &domain.Target{OrderID: "o", ItemID: "i"}
		},
		"no specification":          func(r *domain.OrderRequest) { r.Items[0].SpecificationID = "" },
		"specification too long":    func(r *domain.OrderRequest) { r.Items[0].SpecificationID = long(129) },
		"specification type":        func(r *domain.OrderRequest) { r.Items[0].SpecificationType = "Other" },
		"product order item long":   func(r *domain.OrderRequest) { r.Items[0].ProductOrderItemID = long(129) },
		"offering too long":         func(r *domain.OrderRequest) { r.Items[0].OfferingID = long(129) },
		"too many characteristics":  func(r *domain.OrderRequest) { r.Items[0].Characteristics = make([]domain.Characteristic, 51) },
		"too many relationships":    func(r *domain.OrderRequest) { r.Items[0].Relationships = make([]domain.Relationship, 51) },
		"characteristic no name":    func(r *domain.OrderRequest) { r.Items[0].Characteristics[0].Name = "" },
		"characteristic name long":  func(r *domain.OrderRequest) { r.Items[0].Characteristics[0].Name = long(257) },
		"characteristic value long": func(r *domain.OrderRequest) { r.Items[0].Characteristics[0].Value = long(257) },
		"relationship type":         func(r *domain.OrderRequest) { r.Items[0].Relationships[0].Type = "dependsOn" },
		"relationship to unknown":   func(r *domain.OrderRequest) { r.Items[0].Relationships[0].ItemID = "nope" },
		"relationship to itself":    func(r *domain.OrderRequest) { r.Items[0].Relationships[0].ItemID = "i1.1" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := validRequest()
			mutate(&r)
			err := r.Validate()
			require.Error(t, err)
			assert.ErrorIs(t, err, domain.ErrInvalidRequest)
		})
	}
}

func TestNewOrderIsAcknowledged(t *testing.T) {
	o := domain.NewOrder(validRequest(), now.Add(2*time.Hour).In(time.FixedZone("x", 3600)))

	assert.True(t, domain.IsCanonicalUUID(o.ID))
	assert.Equal(t, domain.StateAcknowledged, o.State)
	assert.Equal(t, "ord-1", o.ExternalID)
	assert.Equal(t, "saga-1", o.SagaID)
	assert.Equal(t, time.UTC, o.CreatedAt.Location())
	require.Len(t, o.Items, 2)
	assert.Equal(t, "add", o.Items[1].Action, "an item without action is an add")
	for _, it := range o.Items {
		assert.Equal(t, domain.StateAcknowledged, it.State)
	}
	assert.Equal(t, []domain.Relationship{{Type: "reliesOn", ItemID: "i1.2"}}, o.Items[0].Relationships)
}

func TestTimesAreKeptAsTheDatabaseKeepsThem(t *testing.T) {
	precise := time.Date(2026, 12, 28, 9, 0, 0, 123456789, time.UTC)
	o := domain.NewOrder(validRequest(), precise)
	assert.Equal(t, precise.Truncate(time.Microsecond), o.CreatedAt)
	_, err := o.Transition(domain.StateInProgress, "", precise.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, precise.Add(time.Second).Truncate(time.Microsecond), *o.StartedAt)
}

func TestStateMachine(t *testing.T) {
	allowed := map[[2]string]bool{
		{"acknowledged", "inProgress"}: true, {"acknowledged", "failed"}: true, {"acknowledged", "cancelled"}: true,
		{"inProgress", "completed"}: true, {"inProgress", "failed"}: true, {"inProgress", "cancelled"}: true,
	}
	states := []string{"acknowledged", "inProgress", "completed", "failed", "cancelled", "unknown"}
	for _, from := range states {
		for _, to := range states {
			assert.Equal(t, allowed[[2]string{from, to}], domain.CanTransition(from, to), "%s to %s", from, to)
		}
	}
}

func TestOrderTransition(t *testing.T) {
	later := now.Add(time.Minute)
	t.Run("the happy path", func(t *testing.T) {
		o := domain.NewOrder(validRequest(), now)
		changed, err := o.Transition(domain.StateInProgress, "", later)
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, domain.StateInProgress, o.State)
		assert.Equal(t, &later, o.StartedAt)
		assert.Equal(t, later, o.UpdatedAt)
		for _, it := range o.Items {
			assert.Equal(t, domain.StateInProgress, it.State)
		}

		changed, err = o.Transition(domain.StateCompleted, "", later.Add(time.Minute))
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, domain.StateCompleted, o.Items[1].State)
		require.NotNil(t, o.CompletedAt)
		assert.Equal(t, later.Add(time.Minute), *o.CompletedAt)
	})
	t.Run("failed keeps the reason", func(t *testing.T) {
		o := domain.NewOrder(validRequest(), now)
		_, err := o.Transition(domain.StateFailed, "no capacity", later)
		require.NoError(t, err)
		assert.Equal(t, "no capacity", o.Reason)
		assert.Equal(t, domain.StateFailed, o.Items[0].State)
		assert.Nil(t, o.CompletedAt)
	})
	t.Run("cancelled keeps the reason and the date", func(t *testing.T) {
		o := domain.NewOrder(validRequest(), now)
		_, err := o.Transition(domain.StateCancelled, "customer changed their mind", later)
		require.NoError(t, err)
		assert.Equal(t, "customer changed their mind", o.CancellationReason)
		assert.Equal(t, &later, o.CancelledAt)
	})
	t.Run("the same state is a no-op", func(t *testing.T) {
		o := domain.NewOrder(validRequest(), now)
		changed, err := o.Transition(domain.StateAcknowledged, "", later)
		require.NoError(t, err)
		assert.False(t, changed)
		assert.Equal(t, now, o.UpdatedAt)
	})
	t.Run("a move the machine does not allow", func(t *testing.T) {
		o := domain.NewOrder(validRequest(), now)
		changed, err := o.Transition(domain.StateCompleted, "", later)
		assert.False(t, changed)
		assert.ErrorIs(t, err, domain.ErrInvalidTransition)
		assert.Equal(t, domain.StateAcknowledged, o.State)
	})
}

func TestOrderRefValidate(t *testing.T) {
	require.NoError(t, domain.OrderRef{ID: "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11"}.Validate())
	require.NoError(t, domain.OrderRef{ExternalID: "ord-1"}.Validate())
	for name, ref := range map[string]domain.OrderRef{
		"neither":           {},
		"both":              {ID: "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11", ExternalID: "x"},
		"not a uuid":        {ID: "nope"},
		"upper case":        {ID: "2B0F2D8E-6C63-4B0E-9F3A-0D2A1C1B7A11"},
		"external too long": {ExternalID: strings.Repeat("x", 129)},
	} {
		assert.ErrorIs(t, ref.Validate(), domain.ErrInvalidRequest, name)
	}
}

func TestTransitionRequestValidate(t *testing.T) {
	ref := domain.OrderRef{ExternalID: "ord-1"}
	for _, to := range []string{"inProgress", "completed", "cancelled"} {
		require.NoError(t, domain.TransitionRequest{Order: ref, To: to}.Validate(), to)
	}
	require.NoError(t, domain.TransitionRequest{Order: ref, To: "failed", Reason: "boom"}.Validate())

	for name, r := range map[string]domain.TransitionRequest{
		"bad ref":          {To: "inProgress"},
		"acknowledged":     {Order: ref, To: "acknowledged"},
		"unknown state":    {Order: ref, To: "paused"},
		"failed no reason": {Order: ref, To: "failed"},
		"reason too long":  {Order: ref, To: "cancelled", Reason: strings.Repeat("x", 257)},
	} {
		err := r.Validate()
		require.Error(t, err, name)
		assert.True(t, errors.Is(err, domain.ErrInvalidRequest), name)
	}
}

func deleteRequest() domain.OrderRequest {
	return domain.OrderRequest{ExternalID: "term-1", Items: []domain.ItemRequest{
		{ID: "1.1", Action: domain.ActionDelete, SpecificationID: "CFS_HSI", Terminates: &domain.Target{OrderID: "ord-1", ItemID: "i1.1"}},
		{ID: "1.2", Action: domain.ActionDelete, SpecificationID: "RFS_GPON", Terminates: &domain.Target{OrderID: "ord-1", ItemID: "i1.2"}},
	}}
}

func TestOrderRequestValidate_DeleteItems(t *testing.T) {
	require.NoError(t, deleteRequest().Validate())

	long := strings.Repeat("x", 200)
	for name, mutate := range map[string]func(*domain.OrderRequest){
		"no target":         func(r *domain.OrderRequest) { r.Items[0].Terminates = nil },
		"no target order":   func(r *domain.OrderRequest) { r.Items[0].Terminates.OrderID = "" },
		"no target item":    func(r *domain.OrderRequest) { r.Items[0].Terminates.ItemID = "" },
		"target order long": func(r *domain.OrderRequest) { r.Items[0].Terminates.OrderID = long },
		"target item long":  func(r *domain.OrderRequest) { r.Items[0].Terminates.ItemID = long },
		"an add among them": func(r *domain.OrderRequest) { r.Items[1].Action, r.Items[1].Terminates = "", nil },
	} {
		r := deleteRequest()
		mutate(&r)
		assert.ErrorIs(t, r.Validate(), domain.ErrInvalidRequest, name)
	}
}

func TestNewOrder_ADeleteOrderIsATermination(t *testing.T) {
	o := domain.NewOrder(deleteRequest(), now)

	assert.True(t, o.IsTermination())
	assert.Equal(t, domain.ActionDelete, o.Items[0].Action)
	assert.Equal(t, &domain.Target{OrderID: "ord-1", ItemID: "i1.2"}, o.Items[1].Terminates)
	assert.False(t, domain.NewOrder(validRequest(), now).IsTermination())
	assert.False(t, domain.Order{}.IsTermination())
}
