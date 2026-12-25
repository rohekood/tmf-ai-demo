package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/core/domain"
)

func TestResourceIDs(t *testing.T) {
	id := domain.NewResourceID()
	assert.True(t, domain.IsResourceID(id))
	assert.NotEqual(t, id, domain.NewResourceID())
	for _, s := range []string{"", "x", "res-1", "{" + id + "}", "urn:uuid:" + id} {
		assert.False(t, domain.IsResourceID(s), s)
	}
}

func TestCheckItemResult(t *testing.T) {
	assert.Equal(t, "qualified", domain.CheckItem{Feasible: true}.Result())
	assert.Equal(t, "unqualified", domain.CheckItem{}.Result())
}

func TestParseSpecTechnologies(t *testing.T) {
	got, err := domain.ParseSpecTechnologies(" CFS_HSI = GPON, ftth ;CFS_DSL=VDSL;; ")
	require.NoError(t, err)
	assert.Equal(t, domain.SpecTechnologies{"CFS_HSI": {"GPON", "ftth"}, "CFS_DSL": {"VDSL"}}, got)

	empty, err := domain.ParseSpecTechnologies("  ")
	require.NoError(t, err)
	assert.Empty(t, empty)

	for _, bad := range []string{"CFS_HSI", "=GPON", "A=", "A=,", "A=GPON;A=VDSL"} {
		_, err := domain.ParseSpecTechnologies(bad)
		assert.Error(t, err, bad)
	}
}

func TestSpecTechnologiesAllows(t *testing.T) {
	tbl := domain.SpecTechnologies{"CFS_HSI": {"GPON", "FTTH"}}
	assert.True(t, domain.SpecTechnologies(nil).Allows("CFS_HSI", "VDSL"), "no table, no requirement")
	assert.True(t, tbl.Allows("CFS_HSI", "gpon"))
	assert.True(t, tbl.Allows("CFS_HSI", "FTTH"))
	assert.False(t, tbl.Allows("CFS_HSI", "VDSL"))
	assert.True(t, tbl.Allows("OTHER", "VDSL"), "unlisted specification")
	assert.True(t, tbl.Allows("", "VDSL"), "no specification")
}
