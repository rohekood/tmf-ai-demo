package nms_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/adapter/nms"
	"tmf/services/service-activation/internal/core/domain"
)

func req(externalID, spec string) domain.ActivationRequest {
	return domain.ActivationRequest{ExternalID: externalID, SpecificationID: spec}
}

func TestMock_PassesEverythingByDefault(t *testing.T) {
	m := nms.NewMock("", " , ")
	ref, err := m.Apply(context.Background(), req("so:1", "RFS_GPON"))
	require.NoError(t, err)
	assert.Equal(t, "mock-nms:so:1", ref, "the reference is derived from the external id: a retry gets the same one")
	again, _ := m.Apply(context.Background(), req("so:1", "RFS_GPON"))
	assert.Equal(t, ref, again)

	res, err := m.Test(context.Background(), req("so:1", "RFS_GPON"), ref)
	require.NoError(t, err)
	assert.True(t, res.Passed)
	assert.Contains(t, res.Detail, ref)
	assert.NoError(t, m.Rollback(context.Background(), ref))
}

func TestMock_RefusesTheConfiguredConfigurations(t *testing.T) {
	m := nms.NewMock("fail-me, RFS_CPE", "")
	for _, r := range []domain.ActivationRequest{req("so:fail-me.1", "RFS_GPON"), req("so:2", "RFS_CPE")} {
		ref, err := m.Apply(context.Background(), r)
		assert.ErrorIs(t, err, domain.ErrRejected, r.ExternalID)
		assert.Empty(t, ref)
	}
	_, err := m.Apply(context.Background(), req("so:3", "RFS_GPON"))
	assert.NoError(t, err, "a request matching no pattern is applied")
}

func TestMock_FailsTheConfiguredTestsWithoutAnError(t *testing.T) {
	m := nms.NewMock("", "bad-line,RFS_GPON")
	for _, r := range []domain.ActivationRequest{req("so:bad-line", "RFS_CPE"), req("so:2", "RFS_GPON")} {
		res, err := m.Test(context.Background(), r, "ref-9")
		require.NoError(t, err, "a failed test is a result, not an error")
		assert.False(t, res.Passed, r.ExternalID)
		assert.Contains(t, res.Detail, "ref-9")
	}
	res, err := m.Test(context.Background(), req("so:3", "RFS_CPE"), "ref")
	require.NoError(t, err)
	assert.True(t, res.Passed)
}

func TestMock_RefusesToTakeBackTheConfiguredConfigurations(t *testing.T) {
	m := nms.NewMock("", "").RefusingRollbackOf(" stuck , ")

	err := m.Rollback(context.Background(), "mock-nms:so:stuck.1")
	assert.ErrorIs(t, err, domain.ErrRejected, "a definite refusal, not a transient error")
	assert.NoError(t, m.Rollback(context.Background(), "mock-nms:so:1"))
}
