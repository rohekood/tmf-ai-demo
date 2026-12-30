package domain_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-configurator/internal/core/domain"
)

func validPolicy() domain.Policy {
	return domain.Policy{
		Name: "p", Status: domain.StatusActive,
		Rules: []domain.Rule{{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "A"}, Target: domain.Selector{Category: "C"}}},
	}
}

func TestValidID(t *testing.T) {
	for _, ok := range []string{"a", "router-requires-access", "0abc", "a.b_c:d-e", strings.Repeat("a", 64), "550e8400-e29b-41d4-a716-446655440000"} {
		assert.True(t, domain.ValidID(ok), ok)
	}
	for _, bad := range []string{"", "-a", "a b", "a/b", strings.Repeat("a", 65), "a\n", "é"} {
		assert.False(t, domain.ValidID(bad), bad)
	}
}

func TestSelectorMatches(t *testing.T) {
	o := domain.Offering{ID: "id-1", Name: "Wifi 6 Router", Categories: []string{"Devices"}}
	assert.True(t, domain.Selector{Offering: "id-1"}.Matches(o), "by id")
	assert.True(t, domain.Selector{Offering: "wifi 6 router"}.Matches(o), "by name, any case")
	assert.False(t, domain.Selector{Offering: "ID-1"}.Matches(o), "ids are exact")
	assert.False(t, domain.Selector{Offering: "Other"}.Matches(o))
	assert.True(t, domain.Selector{Category: "devices"}.Matches(o), "by category, any case")
	assert.False(t, domain.Selector{Category: "Internet"}.Matches(o))
	assert.False(t, domain.Selector{Category: "Wifi 6 Router"}.Matches(o), "a category selector never matches a name")
}

func TestSelectorString(t *testing.T) {
	assert.Equal(t, `offering "A"`, domain.Selector{Offering: "A"}.String())
	assert.Equal(t, `category "C"`, domain.Selector{Category: "C"}.String())
}

func sel(o, c string) domain.Selector { return domain.Selector{Offering: o, Category: c} }

func TestPolicyValidate(t *testing.T) {
	require.NoError(t, validPolicy().Validate())

	rule := func(f func(r *domain.Rule)) domain.Policy {
		p := validPolicy()
		f(&p.Rules[0])
		return p
	}
	tooMany := validPolicy()
	tooMany.Rules = make([]domain.Rule, domain.MaxRules+1)
	for i := range tooMany.Rules {
		tooMany.Rules[i] = validPolicy().Rules[0]
	}
	longName := validPolicy()
	longName.Name = strings.Repeat("n", domain.MaxNameLen+1)
	noName := validPolicy()
	noName.Name = "  "
	badStatus := validPolicy()
	badStatus.Status = "Retired"
	noRules := validPolicy()
	noRules.Rules = nil

	maxRule := func(max int) domain.Policy {
		return rule(func(r *domain.Rule) { *r = domain.Rule{Type: domain.RuleMaxQuantity, Subject: sel("A", ""), Max: max} })
	}
	cases := map[string]struct {
		p    domain.Policy
		want string
	}{
		"no name":          {noName, "name is required"},
		"long name":        {longName, "name is longer"},
		"bad status":       {badStatus, "lifecycleStatus must be"},
		"no rules":         {noRules, "policyRule must hold"},
		"too many rules":   {tooMany, "policyRule must hold"},
		"unknown type":     {rule(func(r *domain.Rule) { r.Type = "forbids" }), "ruleType must be"},
		"subject both":     {rule(func(r *domain.Rule) { r.Subject = sel("A", "C") }), "not both"},
		"subject none":     {rule(func(r *domain.Rule) { r.Subject = sel("", "") }), "policyRule[0].subject must name"},
		"subject blank":    {rule(func(r *domain.Rule) { r.Subject = sel(" ", "") }), "policyRule[0].subject must name"},
		"subject long":     {rule(func(r *domain.Rule) { r.Subject = sel(strings.Repeat("a", domain.MaxNameLen+1), "") }), "longer than"},
		"subject long cat": {rule(func(r *domain.Rule) { r.Subject = sel("", strings.Repeat("a", domain.MaxNameLen+1)) }), "longer than"},
		"target none":      {rule(func(r *domain.Rule) { r.Target = sel("", "") }), "policyRule[0].target must name"},
		"target both":      {rule(func(r *domain.Rule) { r.Target = sel("A", "C") }), "policyRule[0].target must name an offering or a category, not both"},
		"self excludes":    {rule(func(r *domain.Rule) { r.Type, r.Target = domain.RuleExcludes, sel("a", "") }), "target must differ from policyRule[0].subject"},
		"self requires":    {rule(func(r *domain.Rule) { r.Target = sel("A", "") }), "cannot relate offering"},
		"max on requires":  {rule(func(r *domain.Rule) { r.Max = 2 }), "max applies to maxQuantity"},
		"max zero":         {maxRule(0), "max must be between"},
		"max huge":         {maxRule(domain.MaxQuantity + 1), "max must be between"},
		"target on max": {rule(func(r *domain.Rule) {
			*r = domain.Rule{Type: domain.RuleMaxQuantity, Subject: sel("A", ""), Target: sel("B", ""), Max: 1}
		}), "target does not apply"},
		"long message":       {rule(func(r *domain.Rule) { r.Message = strings.Repeat("m", domain.MaxMessageLen+1) }), "message is longer"},
		"second rule is bad": {func() domain.Policy { p := validPolicy(); p.Rules = append(p.Rules, domain.Rule{Type: "x"}); return p }(), "policyRule[1]"},
	}
	for name, tc := range cases {
		err := tc.p.Validate()
		require.ErrorIs(t, err, domain.ErrInvalid, name)
		assert.Contains(t, err.Error(), tc.want, name)
	}

	// The limits themselves are admitted.
	require.NoError(t, maxRule(1).Validate())
	require.NoError(t, maxRule(domain.MaxQuantity).Validate())
	atLimit := validPolicy()
	atLimit.Name = strings.Repeat("n", domain.MaxNameLen)
	atLimit.Rules = tooMany.Rules[:domain.MaxRules]
	atLimit.Rules[0].Message = strings.Repeat("m", domain.MaxMessageLen)
	atLimit.Rules[1].Type = domain.RuleExcludes
	require.NoError(t, atLimit.Validate())
	// The same category on both sides is meaningful (two offerings of one category).
	sameCat := rule(func(r *domain.Rule) { r.Type, r.Subject, r.Target = domain.RuleExcludes, sel("", "C"), sel("", "C") })
	require.NoError(t, sameCat.Validate())
	inactive := validPolicy()
	inactive.Status = domain.StatusInactive
	require.NoError(t, inactive.Validate())
}

func TestUnknownReferences(t *testing.T) {
	offerings := []domain.Offering{{ID: "id-1", Name: "Router", Categories: []string{"Devices"}}}
	rules := []domain.Rule{
		{Type: domain.RuleRequires, Subject: sel("router", ""), Target: sel("", "devices")},
		{Type: domain.RuleRequires, Subject: sel("id-1", ""), Target: sel("Rooter", "")},
		{Type: domain.RuleMaxQuantity, Subject: sel("", "Nope"), Max: 1},
	}
	assert.Equal(t, []string{
		`policyRule[1].target: the catalog has no offering "Rooter"`,
		`policyRule[2].subject: the catalog has no category "Nope"`,
	}, domain.UnknownReferences(rules, offerings))
	assert.Empty(t, domain.UnknownReferences(rules[:1], offerings))
}
