package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-configurator/internal/core/domain"
)

// The demo catalog seed: two access lines in Internet and Fiber, a router in Devices.
var catalog = []domain.Offering{
	{ID: "f1000", Name: "Fiber Internet 1000", Categories: []string{"Internet", "Fiber"}, Available: true},
	{ID: "f500", Name: "Fiber Internet 500 Installed", Categories: []string{"Internet", "Fiber"}, Available: true},
	{ID: "router", Name: "Wifi 6 Router", Categories: []string{"Devices"}, Available: true},
	{ID: "mesh", Name: "Mesh Extender", Categories: []string{"Devices"}, Available: true},
	{ID: "retired", Name: "Old Line", Categories: []string{"Internet"}, Available: false},
}

var demoPolicies = []domain.Policy{
	{ID: "needs-access", Status: domain.StatusActive, Rules: []domain.Rule{{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "Wifi 6 Router"}, Target: domain.Selector{Category: "Internet"}}}},
	{ID: "one-line", Status: domain.StatusActive, Rules: []domain.Rule{{Type: domain.RuleExcludes, Subject: domain.Selector{Offering: "Fiber Internet 1000"}, Target: domain.Selector{Offering: "Fiber Internet 500 Installed"}}}},
	{ID: "one-device", Status: domain.StatusActive, Rules: []domain.Rule{{Type: domain.RuleMaxQuantity, Subject: domain.Selector{Category: "Devices"}, Max: 1}}},
}

func items(pairs ...any) []domain.Item {
	var out []domain.Item
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, domain.Item{OfferingID: pairs[i].(string), Quantity: pairs[i+1].(int)})
	}
	return out
}

func TestCheck_ValidConfiguration(t *testing.T) {
	assert.Empty(t, domain.Check(items("f1000", 1, "router", 1), catalog, demoPolicies))
	assert.Empty(t, domain.Check(items("f500", 1), catalog, demoPolicies), "an access line alone")
	assert.Empty(t, domain.Check(items("f1000", 1), catalog, nil), "no policies, nothing to violate")
}

func TestCheck_MissingDependency(t *testing.T) {
	vs := domain.Check(items("router", 1), catalog, demoPolicies)
	require.Len(t, vs, 1)
	assert.Equal(t, domain.Violation{
		Code: domain.CodeDependencyMissing, PolicyID: "needs-access", RuleIndex: 0, Offerings: []string{"router"},
		Message: `"Wifi 6 Router" requires an offering of category "Internet" in the configuration`,
	}, vs[0])
}

func TestCheck_DependencyMetByAnotherLineButNeverBySelf(t *testing.T) {
	// The router is in Devices, not Internet: an access line satisfies the rule.
	assert.Empty(t, domain.Check(items("router", 1, "f500", 1), catalog, demoPolicies[:1]))
	// An offering in its own target category does not satisfy itself.
	self := []domain.Policy{{ID: "self", Status: domain.StatusActive, Rules: []domain.Rule{{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "Mesh Extender"}, Target: domain.Selector{Category: "Devices"}}}}}
	vs := domain.Check(items("mesh", 1), catalog, self)
	require.Len(t, vs, 1)
	assert.Equal(t, domain.CodeDependencyMissing, vs[0].Code)
	// With a second device present the dependency is met.
	assert.Empty(t, domain.Check(items("mesh", 1, "router", 1), catalog, self))
	// A subject that is absent requires nothing.
	assert.Empty(t, domain.Check(items("f500", 1), catalog, self))
}

func TestCheck_IncompatibleOfferings(t *testing.T) {
	vs := domain.Check(items("f1000", 1, "f500", 1), catalog, demoPolicies)
	require.Len(t, vs, 1)
	assert.Equal(t, domain.Violation{
		Code: domain.CodeIncompatible, PolicyID: "one-line", RuleIndex: 0, Offerings: []string{"f1000", "f500"},
		Message: `"Fiber Internet 1000" cannot be combined with "Fiber Internet 500 Installed"`,
	}, vs[0])
	// Either alone is fine, and the order of the lines does not matter.
	assert.Empty(t, domain.Check(items("f1000", 1), catalog, demoPolicies))
	assert.Len(t, domain.Check(items("f500", 1, "f1000", 1), catalog, demoPolicies), 1)
}

func TestCheck_ExcludesNeverClashesAnOfferingWithItself(t *testing.T) {
	// Subject and target both match the lone offering: no other line, no clash.
	p := []domain.Policy{{ID: "x", Status: domain.StatusActive, Rules: []domain.Rule{{Type: domain.RuleExcludes, Subject: domain.Selector{Category: "Devices"}, Target: domain.Selector{Category: "Devices"}}}}}
	assert.Empty(t, domain.Check(items("router", 1), catalog, p))
	vs := domain.Check(items("router", 1, "mesh", 1), catalog, p)
	require.Len(t, vs, 1)
	assert.Equal(t, []string{"mesh", "router"}, vs[0].Offerings)
}

func TestCheck_QuantityLimit(t *testing.T) {
	assert.Empty(t, domain.Check(items("f1000", 1, "router", 1), catalog, demoPolicies), "exactly the limit")
	vs := domain.Check(items("f1000", 1, "router", 2), catalog, demoPolicies)
	require.Len(t, vs, 1)
	assert.Equal(t, domain.Violation{
		Code: domain.CodeQuantityLimitExceeds, PolicyID: "one-device", RuleIndex: 0, Offerings: []string{"router"},
		Message: `the configuration holds 2 of category "Devices", at most 1 allowed`,
	}, vs[0])
	// Two different devices add up too.
	vs = domain.Check(items("f1000", 1, "router", 1, "mesh", 1), catalog, demoPolicies)
	require.Len(t, vs, 1)
	assert.Equal(t, []string{"mesh", "router"}, vs[0].Offerings)
}

func TestCheck_DuplicateLinesAreMerged(t *testing.T) {
	vs := domain.Check(items("f1000", 1, "router", 1, "router", 1), catalog, demoPolicies)
	require.Len(t, vs, 1, "1 + 1 routers exceed the limit of 1, reported once")
	assert.Equal(t, domain.CodeQuantityLimitExceeds, vs[0].Code)
}

func TestCheck_UnknownAndUnavailableOfferings(t *testing.T) {
	vs := domain.Check(items("ghost", 1, "retired", 1, "ghost", 1), catalog, demoPolicies)
	require.Len(t, vs, 2, "an unknown id is reported once however often it appears")
	assert.Equal(t, domain.Violation{Code: domain.CodeOfferingUnknown, Offerings: []string{"ghost"}, Message: `offering "ghost" is not in the catalog`}, vs[0])
	assert.Equal(t, domain.CodeOfferingUnavailable, vs[1].Code)
	assert.Equal(t, []string{"retired"}, vs[1].Offerings)
	assert.Contains(t, vs[1].Message, `"Old Line"`)
	assert.Empty(t, vs[1].PolicyID)

	// An unavailable offering still takes part in the rules (it is in Internet, so it meets the router's dependency)...
	vs = domain.Check(items("router", 1, "retired", 1), catalog, demoPolicies)
	require.Len(t, vs, 1)
	assert.Equal(t, domain.CodeOfferingUnavailable, vs[0].Code)
	// ...and an unknown one takes no part: it has no categories to meet a dependency with.
	vs = domain.Check(items("router", 1, "ghost", 1), catalog, demoPolicies)
	require.Len(t, vs, 2)
	assert.Equal(t, domain.CodeOfferingUnknown, vs[0].Code)
	assert.Equal(t, domain.CodeDependencyMissing, vs[1].Code)
}

func TestCheck_OnlyActivePoliciesAreEvaluatedAndOrderIsPreserved(t *testing.T) {
	inactive := demoPolicies[0]
	inactive.Status = domain.StatusInactive
	assert.Empty(t, domain.Check(items("router", 1), catalog, []domain.Policy{inactive}))

	// Two violations, in the order of the policies (and of the rules within a policy).
	multi := domain.Policy{ID: "multi", Status: domain.StatusActive, Rules: []domain.Rule{
		{Type: domain.RuleMaxQuantity, Subject: domain.Selector{Category: "Devices"}, Max: 1},
		{Type: domain.RuleRequires, Subject: domain.Selector{Category: "Devices"}, Target: domain.Selector{Category: "Internet"}},
	}}
	vs := domain.Check(items("router", 2), catalog, []domain.Policy{multi, demoPolicies[0]})
	require.Len(t, vs, 3)
	assert.Equal(t, []string{domain.CodeQuantityLimitExceeds, domain.CodeDependencyMissing, domain.CodeDependencyMissing}, []string{vs[0].Code, vs[1].Code, vs[2].Code})
	assert.Equal(t, []int{0, 1, 0}, []int{vs[0].RuleIndex, vs[1].RuleIndex, vs[2].RuleIndex})
	assert.Equal(t, []string{"multi", "multi", "needs-access"}, []string{vs[0].PolicyID, vs[1].PolicyID, vs[2].PolicyID})
}

func TestCheck_CustomMessageAndUnknownRuleType(t *testing.T) {
	p := demoPolicies[0]
	p.Rules = []domain.Rule{{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "Wifi 6 Router"}, Target: domain.Selector{Category: "Internet"}, Message: "buy a line first"}}
	vs := domain.Check(items("router", 1), catalog, []domain.Policy{p})
	require.Len(t, vs, 1)
	assert.Equal(t, "buy a line first", vs[0].Message)
	assert.Equal(t, domain.CodeDependencyMissing, vs[0].Code)

	// A stored rule of a type Validate would refuse is skipped, never read as a limit of 0.
	bogus := domain.Policy{ID: "b", Status: domain.StatusActive, Rules: []domain.Rule{{Type: "bogus", Subject: domain.Selector{Category: "Devices"}}}}
	assert.Empty(t, domain.Check(items("router", 1), catalog, []domain.Policy{bogus}))
}
