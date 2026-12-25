package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
)

func TestPlanResourceRequests(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 123456789, time.UTC)
	o := domain.NewOrder(domain.OrderRequest{ExternalID: "ord-1", Items: []domain.ItemRequest{
		{ID: "1.1", SpecificationID: "CFS_HSI"},
		{ID: "1.2", SpecificationID: "RFS_GPON"},
		{ID: "2.1", SpecificationID: "RFS_CPE"},
		{ID: "3.2", SpecificationID: "RFS_GPON"},
	}}, now)

	reqs := domain.PlanResourceRequests(o, now)

	require.Len(t, reqs, 2, "the CFS and the device need no pool resource")
	assert.Equal(t, o.ID+":1.2", reqs[0].ExternalID)
	assert.Equal(t, o.ID+":3.2", reqs[1].ExternalID)
	assert.Equal(t, []string{domain.ResourcePort, domain.ResourceVLAN, domain.ResourceONT}, reqs[0].Specifications)
	assert.Equal(t, now.Truncate(time.Microsecond), reqs[0].CreatedAt)
	assert.Equal(t, domain.RequestRequested, reqs[0].State)
	reqs[0].Specifications[0] = "changed"
	assert.Equal(t, domain.ResourcePort, domain.PlanResourceRequests(o, now)[0].Specifications[0], "the plan is not shared")
}

func TestResourceExternalID(t *testing.T) {
	id := "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11"
	assert.Equal(t, id+":1.2", domain.ResourceExternalID(id, "1.2"))
	long := domain.ResourceExternalID(id, strings.Repeat("x", 128))
	assert.LessOrEqual(t, len(long), 128)
	assert.Equal(t, long, domain.ResourceExternalID(id, strings.Repeat("x", 128)), "stable")
	assert.NotEqual(t, long, domain.ResourceExternalID(id, strings.Repeat("y", 128)))
}

func TestResourceAnswer(t *testing.T) {
	assert.NoError(t, domain.ResourceAnswer{ExternalID: "a"}.Validate())
	assert.ErrorIs(t, domain.ResourceAnswer{}.Validate(), domain.ErrInvalidRequest)
	assert.ErrorIs(t, domain.ResourceAnswer{ExternalID: strings.Repeat("x", 129)}.Validate(), domain.ErrInvalidRequest)

	assert.Equal(t, "resource allocation failed", domain.ResourceAnswer{}.FailureReason())
	assert.Equal(t, "resource allocation failed: pool empty", domain.ResourceAnswer{Reason: " pool empty "}.FailureReason())
	assert.Len(t, []rune(domain.ResourceAnswer{Reason: strings.Repeat("é", 300)}.FailureReason()), 256)
}
