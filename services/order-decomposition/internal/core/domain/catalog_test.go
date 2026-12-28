package domain_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-decomposition/internal/core/domain"
)

// broadband is the catalog as services/service-catalog seeds it.
func broadband() domain.Catalog {
	return domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "CFS_HSI", Type: domain.TypeCFS, LifecycleStatus: "Active", Dependencies: []string{"RFS_GPON"},
			Offerings: []string{"PO_FIBER_1G_BUNDLE", "PO_FIBER_SERVICE"}, Characteristics: []string{"ProfileID", "VlanID", "QoS", "SiteID"}},
		{ID: "RFS_GPON", Type: domain.TypeRFS, LifecycleStatus: "Active", Characteristics: []string{"OltID", "SlotPort"}},
	})
}

func TestCatalog_RuleForAnOfferingLinkedToACFS(t *testing.T) {
	rule, ok := broadband().RuleFor("PO_FIBER_1G_BUNDLE")

	require.True(t, ok)
	assert.Equal(t, domain.ServiceRef{ID: "CFS_HSI", Type: domain.TypeCFS}, rule.Service)
	assert.Equal(t, []domain.ServiceRef{{ID: "RFS_GPON", Type: domain.TypeRFS}}, rule.RFS)
	assert.Equal(t, []string{"ProfileID", "VlanID", "QoS", "SiteID"}, rule.Characteristics)
}

func TestCatalog_NoRule(t *testing.T) {
	c := broadband()
	for name, offering := range map[string]string{"an offering nobody links": "PO_UNLINKED", "empty": ""} {
		_, ok := c.RuleFor(offering)
		assert.False(t, ok, name)
	}
}

// An RFS linked straight to an offering is a rule with no dependent services: how a Device
// offering reaches RFS_CPE (docs/ANALYSIS_BROADBAND.md s.5.2 step 4) without a CFS in between.
func TestCatalog_AnRFSLinkedToAnOfferingIsAnItemOnItsOwn(t *testing.T) {
	c := domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "RFS_CPE", Type: domain.TypeRFS, LifecycleStatus: "Launched", Offerings: []string{"PO_WIFI6_ROUTER"}},
	})

	rule, ok := c.RuleFor("PO_WIFI6_ROUTER")

	require.True(t, ok)
	assert.Equal(t, domain.ServiceRef{ID: "RFS_CPE", Type: domain.TypeRFS}, rule.Service)
	assert.Empty(t, rule.RFS)
}

func TestCatalog_OnlyAnActiveOrLaunchedSpecificationIsUsed(t *testing.T) {
	for status, want := range map[string]bool{"Active": true, "Launched": true, "In design": false, "Retired": false, "": false} {
		c := domain.NewCatalog(true, []domain.ServiceSpec{
			{ID: "C", Type: domain.TypeCFS, LifecycleStatus: status, Offerings: []string{"o"}}})
		_, ok := c.RuleFor("o")
		assert.Equal(t, want, ok, "status %q", status)
	}
}

func TestCatalog_ADependencyThatCannotBeOrderedBreaksTheRule(t *testing.T) {
	cfs := domain.ServiceSpec{ID: "C", Type: domain.TypeCFS, LifecycleStatus: "Active", Offerings: []string{"o"}}
	rfs := domain.ServiceSpec{ID: "R", Type: domain.TypeRFS, LifecycleStatus: "Active"}
	other := domain.ServiceSpec{ID: "C2", Type: domain.TypeCFS, LifecycleStatus: "Active"}

	tests := map[string]struct {
		specs []domain.ServiceSpec
		deps  []string
		want  bool
	}{
		"missing":                     {[]domain.ServiceSpec{cfs}, []string{"R"}, false},
		"retired":                     {[]domain.ServiceSpec{cfs, {ID: "R", Type: domain.TypeRFS, LifecycleStatus: "Retired"}}, []string{"R"}, false},
		"a CFS dependency is skipped": {[]domain.ServiceSpec{cfs, rfs, other}, []string{"C2", "R"}, true},
		"present":                     {[]domain.ServiceSpec{cfs, rfs}, []string{"R"}, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfs := cfs
			cfs.Dependencies = tc.deps
			specs := append([]domain.ServiceSpec{cfs}, tc.specs[1:]...)
			rule, ok := domain.NewCatalog(true, specs).RuleFor("o")
			assert.Equal(t, tc.want, ok)
			if tc.want {
				assert.Equal(t, []domain.ServiceRef{{ID: "R", Type: domain.TypeRFS}}, rule.RFS)
			}
		})
	}
}

func TestCatalog_Ready(t *testing.T) {
	assert.True(t, broadband().Ready)
	assert.False(t, domain.NewCatalog(false, nil).Ready)
}

func TestSpecDocument_ToSpec(t *testing.T) {
	var doc domain.SpecDocument
	require.NoError(t, json.Unmarshal([]byte(`{"id":"CFS_HSI","@type":"CustomerFacingServiceSpecification",
		"lifecycleStatus":"Active","lastUpdate":"2026-12-24T10:00:00Z","name":"ignored",
		"serviceSpecCharacteristic":[{"name":"ProfileID"}],
		"serviceSpecRelationship":[{"id":"RFS_GPON","relationshipType":"dependency"},{"id":"X","relationshipType":"exclusivity"}],
		"productOffering":[{"id":"PO_A"}]}`), &doc))

	spec, err := doc.ToSpec()

	require.NoError(t, err)
	assert.Equal(t, domain.ServiceSpec{
		ID: "CFS_HSI", Type: domain.TypeCFS, LifecycleStatus: "Active",
		LastUpdate:   time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
		Dependencies: []string{"RFS_GPON"}, Offerings: []string{"PO_A"}, Characteristics: []string{"ProfileID"},
	}, spec)
}

func TestSpecDocument_ToSpecRejectsWhatCannotBeStored(t *testing.T) {
	good := domain.SpecDocument{ID: "x", Type: domain.TypeRFS, LastUpdate: "2026-12-24T10:00:00Z"}
	for name, mutate := range map[string]func(*domain.SpecDocument){
		"no id":          func(d *domain.SpecDocument) { d.ID = "" },
		"unknown type":   func(d *domain.SpecDocument) { d.Type = "ProductSpecification" },
		"no lastUpdate":  func(d *domain.SpecDocument) { d.LastUpdate = "" },
		"bad lastUpdate": func(d *domain.SpecDocument) { d.LastUpdate = "yesterday" },
	} {
		d := good
		mutate(&d)
		_, err := d.ToSpec()
		assert.ErrorIs(t, err, domain.ErrInvalidEvent, name)
	}
	_, err := good.ToSpec()
	assert.NoError(t, err)
}

func TestCatalog_SpecificationsAreListedById(t *testing.T) {
	c := domain.NewCatalog(true, []domain.ServiceSpec{{ID: "b"}, {ID: "a"}})

	assert.Equal(t, []domain.ServiceSpec{{ID: "a"}, {ID: "b"}}, c.Specifications())
	assert.Empty(t, domain.NewCatalog(true, nil).Specifications())
}

func TestCatalog_ATerminationRuleIgnoresTheLifecycleOfTheSpecifications(t *testing.T) {
	retired := domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "C", Type: domain.TypeCFS, LifecycleStatus: "Retired", Dependencies: []string{"R", "C2"}, Offerings: []string{"o"}},
		{ID: "R", Type: domain.TypeRFS, LifecycleStatus: "Retired"},
		{ID: "C2", Type: domain.TypeCFS, LifecycleStatus: "Retired"},
	})
	_, ok := retired.RuleFor("o")
	assert.False(t, ok, "a retired service is not sold any more")

	rule, ok := retired.TerminationRuleFor("o")
	require.True(t, ok, "but it is still taken down")
	assert.Equal(t, domain.ServiceRef{ID: "C", Type: domain.TypeCFS}, rule.Service)
	assert.Equal(t, []domain.ServiceRef{{ID: "R", Type: domain.TypeRFS}}, rule.RFS)

	gone := domain.NewCatalog(true, []domain.ServiceSpec{
		{ID: "C", Type: domain.TypeCFS, LifecycleStatus: "Retired", Dependencies: []string{"R"}, Offerings: []string{"o"}}})
	_, ok = gone.TerminationRuleFor("o")
	assert.False(t, ok, "a specification the catalog deleted cannot be taken down")
	_, ok = gone.TerminationRuleFor("unlinked")
	assert.False(t, ok)
}
