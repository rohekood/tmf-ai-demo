package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/promotion/internal/core/domain"
)

const (
	offeringA = "5b7e0d0a-0000-4000-8000-000000000001"
	offeringB = "5b7e0d0a-0000-4000-8000-000000000002"
)

func at(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

// valid is a promotion of the supported subset: 15 % off one offering.
func valid() domain.Promotion {
	p := domain.Promotion{
		Name: "Winter 15",
		Patterns: []domain.Pattern{{Name: "winter-15", Actions: []domain.Action{
			{Type: domain.ActionPercentage, Value: "15", OfferingID: offeringA},
		}}},
	}
	p.ApplyDefaults()
	return p
}

func TestApplyDefaults_FillsTypeAndStatusAndKeepsWhatIsGiven(t *testing.T) {
	p := domain.Promotion{}
	p.ApplyDefaults()
	assert.Equal(t, domain.TypeDiscount, p.PromotionType)
	assert.Equal(t, domain.StatusDraft, p.LifecycleStatus)

	p = domain.Promotion{PromotionType: "Other", LifecycleStatus: domain.StatusRelease}
	p.ApplyDefaults()
	assert.Equal(t, "Other", p.PromotionType)
	assert.Equal(t, domain.StatusRelease, p.LifecycleStatus)
}

func TestValidate_AcceptsTheSupportedSubset(t *testing.T) {
	p := valid()
	assert.NoError(t, p.Validate())

	// Every offering: one action without an entity ref; several offerings with the same percentage
	// (15 and 15.0 are the same value); validFor with one or both bounds.
	p = valid()
	p.Patterns[0].Actions = []domain.Action{{Type: domain.ActionPercentage, Value: "100"}}
	assert.NoError(t, p.Validate())
	p.Patterns[0].Actions = []domain.Action{
		{Type: domain.ActionPercentage, Value: "15", OfferingID: offeringA},
		{Type: domain.ActionPercentage, Value: "15.0", OfferingID: offeringB},
	}
	prio := 3
	p.Patterns[0].Priority = &prio
	for _, v := range []domain.TimePeriod{
		{},
		{StartDateTime: at("2027-01-01T00:00:00Z")},
		{EndDateTime: at("2027-03-01T00:00:00Z")},
		{StartDateTime: at("2027-01-01T00:00:00Z"), EndDateTime: at("2027-03-01T00:00:00Z")},
	} {
		p.ValidFor = v
		assert.NoError(t, p.Validate())
	}
	for _, s := range []string{"draft", "test", "waitForApproval", "release", "suspend", "retirement"} {
		p.LifecycleStatus = s
		assert.NoError(t, p.Validate(), s)
	}
}

// Every rule of the design's section 4 is rejected as a ValidationError naming the field.
func TestValidate_RejectsWhatTheSubsetExcludes(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*domain.Promotion)
		want   string
	}{
		"promotionType other than Discount": {func(p *domain.Promotion) { p.PromotionType = "Award" }, "promotionType"},
		"actionType other than percentage":  {func(p *domain.Promotion) { p.Patterns[0].Actions[0].Type = "voucher" }, "actionType"},
		"actionValue zero":                  {func(p *domain.Promotion) { p.Patterns[0].Actions[0].Value = "0" }, "actionValue"},
		"actionValue negative":              {func(p *domain.Promotion) { p.Patterns[0].Actions[0].Value = "-5" }, "actionValue"},
		"actionValue above 100":             {func(p *domain.Promotion) { p.Patterns[0].Actions[0].Value = "100.01" }, "actionValue"},
		"actionValue not a decimal":         {func(p *domain.Promotion) { p.Patterns[0].Actions[0].Value = "1e1" }, "actionValue"},
		"actionValue empty":                 {func(p *domain.Promotion) { p.Patterns[0].Actions[0].Value = "" }, "actionValue"},
		"mixed actionValues": {func(p *domain.Promotion) {
			p.Patterns[0].Actions = append(p.Patterns[0].Actions, domain.Action{Type: domain.ActionPercentage, Value: "20", OfferingID: offeringB})
		}, "one percentage per promotion"},
		"any criterion":    {func(p *domain.Promotion) { p.Patterns[0].Criteria = 1 }, "criteriaGroup"},
		"two patterns":     {func(p *domain.Promotion) { p.Patterns = append(p.Patterns, p.Patterns[0]) }, "exactly one"},
		"no pattern":       {func(p *domain.Promotion) { p.Patterns = nil }, "exactly one"},
		"pattern validFor": {func(p *domain.Promotion) { p.Patterns[0].HasValidFor = true }, "pattern[0].validFor"},
		"no action":        {func(p *domain.Promotion) { p.Patterns[0].Actions = nil }, "at least one action"},
		"validFor end = start": {func(p *domain.Promotion) {
			p.ValidFor = domain.TimePeriod{StartDateTime: at("2027-01-01T00:00:00Z"), EndDateTime: at("2027-01-01T00:00:00Z")}
		}, "after"},
		"validFor end < start": {func(p *domain.Promotion) {
			p.ValidFor = domain.TimePeriod{StartDateTime: at("2027-03-01T00:00:00Z"), EndDateTime: at("2027-01-01T00:00:00Z")}
		}, "after"},
		"scoped plus global mix": {func(p *domain.Promotion) {
			p.Patterns[0].Actions = append(p.Patterns[0].Actions, domain.Action{Type: domain.ActionPercentage, Value: "15"})
		}, "mixes"},
		"global then scoped mix": {func(p *domain.Promotion) {
			p.Patterns[0].Actions = []domain.Action{{Type: domain.ActionPercentage, Value: "15"}, {Type: domain.ActionPercentage, Value: "15", OfferingID: offeringA}}
		}, "mixes"},
		"offering id not a uuid": {func(p *domain.Promotion) { p.Patterns[0].Actions[0].OfferingID = "PO_FIBER" }, "uuid"},
		"offering named twice": {func(p *domain.Promotion) {
			p.Patterns[0].Actions = append(p.Patterns[0].Actions, p.Patterns[0].Actions[0])
		}, "another action"},
		"blank name":     {func(p *domain.Promotion) { p.Name = "  " }, "name is required"},
		"name too long":  {func(p *domain.Promotion) { p.Name = string(make([]rune, 201)) + "x" }, "at most 200"},
		"unknown status": {func(p *domain.Promotion) { p.LifecycleStatus = "Active" }, "lifecycleStatus"},
		"empty status":   {func(p *domain.Promotion) { p.LifecycleStatus = "" }, "lifecycleStatus"},
	} {
		t.Run(name, func(t *testing.T) {
			p := valid()
			tc.mutate(&p)
			err := p.Validate()
			require.Error(t, err)
			assert.True(t, domain.IsValidation(err))
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestValidate_NameLimitCountsCharactersNotBytes(t *testing.T) {
	p := valid()
	p.Name = ""
	for range 200 {
		p.Name += "ä"
	}
	assert.NoError(t, p.Validate())
}

func TestIsValidation_FalseForOtherErrors(t *testing.T) {
	assert.False(t, domain.IsValidation(domain.ErrNotFound))
	assert.False(t, domain.IsValidation(nil))
}

func TestStatusHelpers(t *testing.T) {
	assert.True(t, domain.ValidStatus("release"))
	assert.False(t, domain.ValidStatus("Release"))
	assert.Equal(t, "draft, test, waitForApproval, release, suspend, retirement", domain.StatusList())
}

func TestApply_MergesOnlyWhatThePatchNames(t *testing.T) {
	current := valid()
	current.Description = "d"
	current.ValidFor = domain.TimePeriod{StartDateTime: at("2027-01-01T00:00:00Z")}

	same, err := current.Apply(domain.Patch{})
	require.NoError(t, err)
	assert.Equal(t, current, same)

	name, desc, typ, status := "New", "", domain.TypeDiscount, domain.StatusRelease
	patterns := []domain.Pattern{{Actions: []domain.Action{{Type: domain.ActionPercentage, Value: "5"}}}}
	got, err := current.Apply(domain.Patch{Name: &name, Description: &desc, PromotionType: &typ, LifecycleStatus: &status,
		ValidFor: &domain.TimePeriod{}, Patterns: &patterns})
	require.NoError(t, err)
	assert.Equal(t, "New", got.Name)
	assert.Empty(t, got.Description)
	assert.Equal(t, domain.StatusRelease, got.LifecycleStatus)
	assert.Equal(t, domain.TimePeriod{}, got.ValidFor, "an empty period opens both ends")
	assert.Equal(t, patterns, got.Patterns)
	assert.Equal(t, "Winter 15", current.Name, "the receiver is not changed")
}

func TestApply_RetirementIsTerminal(t *testing.T) {
	retired := valid()
	retired.LifecycleStatus = domain.StatusRetirement
	for _, s := range []string{domain.StatusDraft, domain.StatusRelease, domain.StatusSuspend} {
		_, err := retired.Apply(domain.Patch{LifecycleStatus: &s})
		require.Error(t, err, s)
		assert.True(t, domain.IsValidation(err))
		assert.Contains(t, err.Error(), "terminal")
	}
	// Repeating the status, or editing something else, is not a status change.
	same := domain.StatusRetirement
	name := "Renamed"
	got, err := retired.Apply(domain.Patch{LifecycleStatus: &same, Name: &name})
	require.NoError(t, err)
	assert.Equal(t, "Renamed", got.Name)
}
