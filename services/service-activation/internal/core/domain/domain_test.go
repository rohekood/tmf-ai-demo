package domain_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/core/domain"
)

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func validRequest() domain.ActivationRequest {
	return domain.ActivationRequest{
		ExternalID: "so-1:1.1", ServiceOrderID: "so-1", ItemID: "1.1", SagaID: "saga-1",
		SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification",
		Characteristics: []domain.Characteristic{{Name: "vlan", Value: "100"}},
	}
}

func TestValidate(t *testing.T) {
	require.NoError(t, validRequest().Validate())

	for name, mutate := range map[string]func(*domain.ActivationRequest){
		"no external id":      func(r *domain.ActivationRequest) { r.ExternalID = " " },
		"no service order id": func(r *domain.ActivationRequest) { r.ServiceOrderID = "" },
		"no item id":          func(r *domain.ActivationRequest) { r.ItemID = "" },
		"no specification":    func(r *domain.ActivationRequest) { r.SpecificationID = "" },
		"long external id":    func(r *domain.ActivationRequest) { r.ExternalID = strings.Repeat("x", 129) },
		"too many characteristics": func(r *domain.ActivationRequest) {
			r.Characteristics = make([]domain.Characteristic, 51)
			for i := range r.Characteristics {
				r.Characteristics[i].Name = "n"
			}
		},
		"blank characteristic name": func(r *domain.ActivationRequest) { r.Characteristics[0].Name = " " },
		"long characteristic name":  func(r *domain.ActivationRequest) { r.Characteristics[0].Name = strings.Repeat("n", 129) },
		"long characteristic value": func(r *domain.ActivationRequest) { r.Characteristics[0].Value = strings.Repeat("v", 1025) },
	} {
		t.Run(name, func(t *testing.T) {
			r := validRequest()
			mutate(&r)
			assert.ErrorIs(t, r.Validate(), domain.ErrInvalid)
		})
	}

	t.Run("the limits themselves are valid", func(t *testing.T) {
		r := validRequest()
		r.ExternalID = strings.Repeat("é", 128)
		r.Characteristics = []domain.Characteristic{{Name: strings.Repeat("n", 128), Value: strings.Repeat("v", 1024)}}
		assert.NoError(t, r.Validate())
	})
}

func TestNewActivationIsRequestedAndRoundTripsTheRequest(t *testing.T) {
	a := domain.New("id-1", validRequest(), t0)
	assert.Equal(t, domain.StateRequested, a.State)
	assert.False(t, a.Final())
	assert.Equal(t, t0, a.CreatedAt)
	assert.Equal(t, validRequest(), a.Request())
}

func TestOutcomes(t *testing.T) {
	later := t0.Add(time.Minute)

	t.Run("a passed test completes", func(t *testing.T) {
		a := domain.New("id", validRequest(), t0)
		a.Complete("ref-1", "all good", later)
		assert.Equal(t, domain.StateCompleted, a.State)
		assert.Equal(t, "ref-1", a.ConfigurationRef)
		assert.Equal(t, domain.TestPassed, a.TestResult)
		assert.Equal(t, "all good", a.TestDetail)
		assert.Empty(t, a.Reason)
		assert.True(t, a.Final())
		assert.Equal(t, &later, a.CompletedAt)
		assert.Equal(t, later, a.UpdatedAt)
		assert.Equal(t, domain.EvtServiceActivationCompleted, a.EventKey())
	})

	t.Run("a refusal fails without a test", func(t *testing.T) {
		a := domain.New("id", validRequest(), t0)
		a.FailRejected("no capacity", later)
		assert.Equal(t, domain.StateFailed, a.State)
		assert.Equal(t, "activation rejected by the network: no capacity", a.Reason)
		assert.Empty(t, a.TestResult)
		assert.Empty(t, a.ConfigurationRef)
		assert.False(t, a.RolledBack)
		assert.Equal(t, &later, a.CompletedAt)
		assert.Equal(t, domain.EvtServiceActivationFailed, a.EventKey())
	})

	t.Run("giving up on an unavailable network fails without a test", func(t *testing.T) {
		a := domain.New("id", validRequest(), t0)
		a.FailUnavailable("ref-1", "connection refused", true, later)
		assert.Equal(t, domain.StateFailed, a.State)
		assert.Equal(t, "network unavailable, gave up retrying: connection refused", a.Reason)
		assert.Equal(t, "ref-1", a.ConfigurationRef)
		assert.True(t, a.RolledBack)
		assert.Empty(t, a.TestResult, "the test never ran")
		assert.Equal(t, &later, a.CompletedAt)
		assert.Equal(t, domain.EvtServiceActivationFailed, a.EventKey())
	})

	t.Run("a failed test fails with the configuration it tested", func(t *testing.T) {
		a := domain.New("id", validRequest(), t0)
		a.FailTest("ref-1", "no sync", true, later)
		assert.Equal(t, domain.StateFailed, a.State)
		assert.Equal(t, "post-activation test failed: no sync", a.Reason)
		assert.Equal(t, domain.TestFailed, a.TestResult)
		assert.Equal(t, "no sync", a.TestDetail)
		assert.Equal(t, "ref-1", a.ConfigurationRef)
		assert.True(t, a.RolledBack)
		assert.Equal(t, domain.EvtServiceActivationFailed, a.EventKey())
	})

	t.Run("reason and detail are cut to their columns", func(t *testing.T) {
		a := domain.New("id", validRequest(), t0)
		a.FailTest("ref", strings.Repeat("é", 600), false, later)
		assert.Len(t, []rune(a.Reason), domain.MaxReasonLen)
		assert.Len(t, []rune(a.TestDetail), domain.MaxDetailLen)
		b := domain.New("id", validRequest(), t0)
		b.FailRejected(strings.Repeat("x", 600), later)
		assert.Len(t, []rune(b.Reason), domain.MaxReasonLen)
		c := domain.New("id", validRequest(), t0)
		c.Complete("ref", strings.Repeat("x", 600), later)
		assert.Len(t, []rune(c.TestDetail), domain.MaxDetailLen)
	})
}

func TestTruncateKeepsShortTextAndCutsOnCharacters(t *testing.T) {
	assert.Equal(t, "abc", domain.Truncate("abc", 3))
	assert.Equal(t, "ab", domain.Truncate("abc", 2))
	assert.Equal(t, "éé", domain.Truncate("ééé", 2))
}

func TestValidState(t *testing.T) {
	for _, s := range []string{"requested", "completed", "failed"} {
		assert.True(t, domain.ValidState(s), s)
	}
	for _, s := range []string{"", "done", "inProgress"} {
		assert.False(t, domain.ValidState(s), s)
	}
}

func TestErrRejectedIsDistinct(t *testing.T) {
	assert.False(t, errors.Is(domain.ErrInvalid, domain.ErrRejected))
}

func validDeactivation() domain.DeactivationRequest {
	return domain.DeactivationRequest{
		ExternalID: "term-1:1.2", ServiceOrderID: "term-1", ItemID: "1.2", SagaID: "saga-1",
		ActivationExternalID: "so-1:1.1", SpecificationID: "RFS_GPON",
	}
}

func TestDeactivationRequest_Validate(t *testing.T) {
	require.NoError(t, validDeactivation().Validate())

	for name, mutate := range map[string]func(*domain.DeactivationRequest){
		"no external id":      func(r *domain.DeactivationRequest) { r.ExternalID = " " },
		"no service order id": func(r *domain.DeactivationRequest) { r.ServiceOrderID = "" },
		"no item id":          func(r *domain.DeactivationRequest) { r.ItemID = "" },
		"no activation":       func(r *domain.DeactivationRequest) { r.ActivationExternalID = "" },
		"no specification":    func(r *domain.DeactivationRequest) { r.SpecificationID = "" },
		"long activation id":  func(r *domain.DeactivationRequest) { r.ActivationExternalID = strings.Repeat("x", 129) },
	} {
		assert.ErrorIs(t, func() error { r := validDeactivation(); mutate(&r); return r.Validate() }(), domain.ErrInvalid, name)
	}
}

func TestDeactivation_LifecycleAndEventKey(t *testing.T) {
	d := domain.NewDeactivation("id-1", validDeactivation(), t0)
	assert.Equal(t, domain.StateRequested, d.State)
	assert.False(t, d.Final())
	assert.Equal(t, "so-1:1.1", d.ActivationExternalID)

	done := d
	done.Complete("ref-1", t0.Add(time.Minute))
	assert.True(t, done.Final())
	assert.Equal(t, "ref-1", done.ConfigurationRef)
	assert.Equal(t, t0.Add(time.Minute), *done.CompletedAt)
	assert.Equal(t, domain.EvtServiceDeactivationCompleted, done.EventKey())

	failed := d
	failed.Fail(strings.Repeat("é", 400), t0.Add(time.Minute))
	assert.Equal(t, domain.StateFailed, failed.State)
	assert.Len(t, []rune(failed.Reason), domain.MaxReasonLen)
	assert.Equal(t, domain.EvtServiceDeactivationFailed, failed.EventKey())
}
