package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
)

func TestPlanActivations_OnePerResourceFacingItemInItemOrder(t *testing.T) {
	o := domain.Order{ID: "so-1", SagaID: "saga-1", Items: []domain.OrderItem{
		{ID: "cfs", SpecificationID: "CFS_HSI", SpecificationType: "CustomerFacingServiceSpecification"},
		{ID: "gpon", SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification",
			Characteristics: []domain.Characteristic{{Name: "vlan", Value: "100"}}},
		{ID: "cpe", SpecificationID: "RFS_CPE", SpecificationType: "ResourceFacingServiceSpecification"},
		{ID: "untyped", SpecificationID: "RFS_GPON"},
		{ID: "unknown", SpecificationID: "SOMETHING"},
	}}

	got := domain.PlanActivations(o, time.Date(2026, 12, 28, 9, 0, 0, 123456789, time.UTC))

	require.Len(t, got, 3, "the CFS and an untyped item that needs no resources are not activated")
	assert.Equal(t, "so-1:gpon", got[0].ExternalID)
	assert.Equal(t, "so-1:cpe", got[1].ExternalID)
	assert.Equal(t, "so-1:untyped", got[2].ExternalID, "an item without @referredType that needs resources is resource facing")
	assert.Equal(t, domain.ActivationRequested, got[0].State)
	assert.Equal(t, "saga-1", got[0].SagaID)
	assert.Equal(t, "RFS_GPON", got[0].SpecificationID)
	assert.Equal(t, []domain.Characteristic{{Name: "vlan", Value: "100"}}, got[0].Characteristics)
	assert.Equal(t, 123456000, got[0].CreatedAt.Nanosecond(), "stamped to the microsecond like the database")
}

func TestActivation_OnlyCharacteristicsTheNetworkSideAcceptsAreSent(t *testing.T) {
	a := domain.Activation{Characteristics: []domain.Characteristic{
		{Name: "ok", Value: "1"}, {Name: strings.Repeat("n", 129), Value: "dropped"}, {Name: strings.Repeat("é", 128), Value: "kept"},
	}}

	got := a.ActivationCharacteristics()

	require.Len(t, got, 2)
	assert.Equal(t, "ok", got[0].Name)
	assert.Equal(t, "kept", got[1].Value)
}

func TestActivationResult_ValidateAndFailureReason(t *testing.T) {
	assert.Error(t, domain.ActivationResult{}.Validate())
	assert.Error(t, domain.ActivationResult{ExternalID: strings.Repeat("x", 129)}.Validate())
	assert.NoError(t, domain.ActivationResult{ExternalID: "so:i"}.Validate())

	assert.Equal(t, "service activation failed", domain.ActivationResult{}.FailureReason())
	assert.Equal(t, "service activation failed: no sync", domain.ActivationResult{Reason: " no sync "}.FailureReason())
	assert.Len(t, []rune(domain.ActivationResult{Reason: strings.Repeat("é", 400)}.FailureReason()), 256)
	assert.Equal(t, "service deactivation failed: no sync", domain.ActivationResult{Deactivation: true, Reason: "no sync"}.FailureReason())
}

func TestPlanDeactivation_KeysTheDeactivationByTheDeleteItem(t *testing.T) {
	o := domain.NewOrder(domain.OrderRequest{ExternalID: "term-1", SagaID: "saga-t", Items: []domain.ItemRequest{{
		ID: "1.2", Action: domain.ActionDelete, SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification",
		Terminates: &domain.Target{OrderID: "ord-1", ItemID: "i1.2"}}}}, now)

	a := domain.PlanDeactivation(o, o.Items[0], domain.Activation{ExternalID: "sold:i1.2"}, now)

	assert.Equal(t, domain.ResourceExternalID(o.ID, "1.2"), a.ExternalID)
	assert.Equal(t, "sold:i1.2", a.TargetExternalID)
	assert.Equal(t, o.ID, a.ServiceOrderID)
	assert.Equal(t, "1.2", a.ItemID)
	assert.Equal(t, "saga-t", a.SagaID)
	assert.Equal(t, "RFS_GPON", a.SpecificationID)
	assert.Equal(t, domain.ActivationRequested, a.State)
}

func TestCompensationExternalID_IsStableAndBounded(t *testing.T) {
	short := domain.CompensationExternalID("so-1:i1")
	assert.Equal(t, "so-1:i1:undo", short)

	long := strings.Repeat("x", 128)
	got := domain.CompensationExternalID(long)
	assert.LessOrEqual(t, len(got), 128, "Service Activation accepts at most 128 characters")
	assert.True(t, strings.HasSuffix(got, ":undo"))
	assert.Equal(t, got, domain.CompensationExternalID(long), "stable")
	assert.NotEqual(t, got, domain.CompensationExternalID(strings.Repeat("y", 128)))
}

func TestPlanCompensation_UndoesTheActivation(t *testing.T) {
	act := domain.Activation{ExternalID: "so-1:i1", ServiceOrderID: "so-1", ItemID: "i1", SagaID: "s", SpecificationID: "RFS_GPON",
		SpecificationType: "ResourceFacingServiceSpecification", State: domain.ActivationCancelled}

	got := domain.PlanCompensation(act, time.Date(2027, 1, 1, 9, 0, 0, 123456789, time.UTC))

	assert.Equal(t, "so-1:i1:undo", got.ExternalID)
	assert.Equal(t, "so-1:i1", got.TargetExternalID)
	assert.Equal(t, "so-1", got.ServiceOrderID)
	assert.Equal(t, "i1", got.ItemID)
	assert.Equal(t, "s", got.SagaID)
	assert.Equal(t, "RFS_GPON", got.SpecificationID)
	assert.Equal(t, "ResourceFacingServiceSpecification", got.SpecificationType)
	assert.Equal(t, domain.ActivationRequested, got.State)
}

func TestNewCompensation_RecordsTheFirstSendOfTheDeactivation(t *testing.T) {
	act := domain.Activation{ExternalID: "so-1:i1", ServiceOrderID: "so-1", ItemID: "i1", State: domain.ActivationCancelled}

	got := domain.NewCompensation(act, time.Date(2027, 1, 1, 9, 0, 0, 123456789, time.UTC))

	assert.Equal(t, domain.Compensation{
		ExternalID: "so-1:i1:undo", ActivationExternalID: "so-1:i1", ServiceOrderID: "so-1", ItemID: "i1",
		State: domain.CompensationRequested, Attempts: 1,
		CreatedAt: time.Date(2027, 1, 1, 9, 0, 0, 123456000, time.UTC), UpdatedAt: time.Date(2027, 1, 1, 9, 0, 0, 123456000, time.UTC),
	}, got)
}
