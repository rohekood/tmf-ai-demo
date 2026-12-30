package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"
	"tmf/services/product-configurator/internal/usecase"
)

var errBoom = errors.New("boom")

// memRepo is an in-memory policy store; failOn makes the named method fail.
type memRepo struct {
	policies map[string]domain.Policy
	failOn   string
	statuses []string // the status filter of each List call
}

func newRepo(ps ...domain.Policy) *memRepo {
	r := &memRepo{policies: map[string]domain.Policy{}}
	for _, p := range ps {
		r.policies[p.ID] = p
	}
	return r
}

func (r *memRepo) fail(m string) error {
	if r.failOn == m {
		return errBoom
	}
	return nil
}

func (r *memRepo) Create(_ context.Context, p domain.Policy) error {
	if err := r.fail("Create"); err != nil {
		return err
	}
	r.policies[p.ID] = p
	return nil
}

func (r *memRepo) Get(_ context.Context, id string) (domain.Policy, error) {
	if err := r.fail("Get"); err != nil {
		return domain.Policy{}, err
	}
	p, ok := r.policies[id]
	if !ok {
		return domain.Policy{}, domain.ErrNotFound
	}
	return p, nil
}

func (r *memRepo) List(_ context.Context, status string, offset, limit int) ([]domain.Policy, error) {
	r.statuses = append(r.statuses, status)
	if err := r.fail("List"); err != nil {
		return nil, err
	}
	return []domain.Policy{{ID: "listed", Name: status}}, nil
}

func (r *memRepo) ListActive(context.Context) ([]domain.Policy, error) {
	if err := r.fail("ListActive"); err != nil {
		return nil, err
	}
	var out []domain.Policy
	for _, p := range r.policies {
		if p.Status == domain.StatusActive {
			out = append(out, p)
		}
	}
	return out, nil
}

func (r *memRepo) Update(_ context.Context, p domain.Policy) error {
	if err := r.fail("Update"); err != nil {
		return err
	}
	r.policies[p.ID] = p
	return nil
}

func (r *memRepo) Delete(_ context.Context, id string) error {
	if err := r.fail("Delete"); err != nil {
		return err
	}
	delete(r.policies, id)
	return nil
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.FixedZone("x", 3600))

// policyCatalog knows the offering A and the category C that rule() names.
func policyCatalog() *fakeCatalog {
	return &fakeCatalog{offerings: []domain.Offering{{ID: "a-id", Name: "A", Categories: []string{"C"}}}}
}

func policies(r *memRepo) *usecase.Policies {
	return usecase.NewPolicies(r, policyCatalog(), func() string { return "new-id" }, func() time.Time { return t0 })
}

func rule() domain.Rule {
	return domain.Rule{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "A"}, Target: domain.Selector{Category: "C"}}
}

func TestCreate_SetsIdentityVersionTimesAndDefaultStatus(t *testing.T) {
	r := newRepo()
	got, _, err := policies(r).Create(context.Background(), domain.Policy{ID: "client-id", Version: 9, Name: "p", Rules: []domain.Rule{rule()}})
	require.NoError(t, err)
	assert.Equal(t, "new-id", got.ID, "the id is the service's, never the client's")
	assert.Equal(t, 1, got.Version)
	assert.Equal(t, domain.StatusActive, got.Status)
	assert.Equal(t, t0.UTC(), got.CreatedAt)
	assert.Equal(t, got.CreatedAt, got.UpdatedAt)
	assert.Equal(t, got, r.policies["new-id"])

	inactive, _, err := policies(r).Create(context.Background(), domain.Policy{Name: "q", Status: domain.StatusInactive, Rules: []domain.Rule{rule()}})
	require.NoError(t, err)
	assert.Equal(t, domain.StatusInactive, inactive.Status)
}

func TestCreate_RefusesAnInvalidPolicyAndReportsStoreFailures(t *testing.T) {
	r := newRepo()
	_, _, err := policies(r).Create(context.Background(), domain.Policy{Name: "p"})
	require.ErrorIs(t, err, domain.ErrInvalid)
	assert.Empty(t, r.policies, "nothing is stored")

	r.failOn = "Create"
	_, _, err = policies(r).Create(context.Background(), domain.Policy{Name: "p", Rules: []domain.Rule{rule()}})
	require.ErrorIs(t, err, errBoom)
	assert.NotErrorIs(t, err, domain.ErrInvalid)
}

func TestGetAndDelegatedReads(t *testing.T) {
	r := newRepo(domain.Policy{ID: "a", Name: "A"})
	got, err := policies(r).Get(context.Background(), "a")
	require.NoError(t, err)
	assert.Equal(t, "A", got.Name)
	_, err = policies(r).Get(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	require.NoError(t, policies(r).Delete(context.Background(), "a"))
	assert.Empty(t, r.policies)
	r.failOn = "Delete"
	assert.ErrorIs(t, policies(r).Delete(context.Background(), "a"), errBoom)
}

func TestList_ValidatesTheStatusFilter(t *testing.T) {
	r := newRepo()
	for _, s := range []string{"", domain.StatusActive, domain.StatusInactive} {
		got, err := policies(r).List(context.Background(), s, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, s, got[0].Name)
	}
	assert.Equal(t, []string{"", "Active", "Inactive"}, r.statuses)
	_, err := policies(r).List(context.Background(), "Retired", 0, 10)
	require.ErrorIs(t, err, domain.ErrInvalid)
	assert.Len(t, r.statuses, 3, "an invalid filter never reaches the store")
}

func TestPatch(t *testing.T) {
	base := domain.Policy{ID: "a", Name: "A", Description: "d", Status: domain.StatusActive, Version: 3, Rules: []domain.Rule{rule()}, CreatedAt: t0.Add(-time.Hour), UpdatedAt: t0.Add(-time.Hour)}
	str := func(s string) *string { return &s }
	newRules := []domain.Rule{{Type: domain.RuleMaxQuantity, Subject: domain.Selector{Category: "Devices"}, Max: 2}}

	r := newRepo(base)
	got, _, err := policies(r).Patch(context.Background(), "a", ports.PolicyPatch{Name: str("B"), Description: str("e"), Status: str(domain.StatusInactive), Rules: &newRules})
	require.NoError(t, err)
	assert.Equal(t, domain.Policy{ID: "a", Name: "B", Description: "e", Status: domain.StatusInactive, Version: 4, Rules: newRules, CreatedAt: base.CreatedAt, UpdatedAt: t0.UTC()}, got)
	assert.Equal(t, got, r.policies["a"])

	// An empty patch keeps every field but still counts as a change.
	r = newRepo(base)
	got, _, err = policies(r).Patch(context.Background(), "a", ports.PolicyPatch{})
	require.NoError(t, err)
	assert.Equal(t, "A", got.Name)
	assert.Equal(t, "d", got.Description)
	assert.Equal(t, domain.StatusActive, got.Status)
	assert.Equal(t, base.Rules, got.Rules)
	assert.Equal(t, 4, got.Version)
}

func TestPatch_Failures(t *testing.T) {
	base := domain.Policy{ID: "a", Name: "A", Status: domain.StatusActive, Version: 1, Rules: []domain.Rule{rule()}}
	empty := ""
	r := newRepo(base)
	_, _, err := policies(r).Patch(context.Background(), "nope", ports.PolicyPatch{})
	require.ErrorIs(t, err, domain.ErrNotFound)

	_, _, err = policies(r).Patch(context.Background(), "a", ports.PolicyPatch{Name: &empty})
	require.ErrorIs(t, err, domain.ErrInvalid)
	assert.Equal(t, base, r.policies["a"], "an invalid patch changes nothing")

	r.failOn = "Update"
	_, _, err = policies(r).Patch(context.Background(), "a", ports.PolicyPatch{})
	assert.ErrorIs(t, err, errBoom)
	r.failOn = "Get"
	_, _, err = policies(r).Patch(context.Background(), "a", ports.PolicyPatch{})
	assert.ErrorIs(t, err, errBoom)
}

type fakeCatalog struct {
	offerings []domain.Offering
	err       error
	calls     int
}

func (c *fakeCatalog) Offerings(context.Context) ([]domain.Offering, error) {
	c.calls++
	return c.offerings, c.err
}

func TestConfigurator_ChecksAgainstTheCatalogAndActivePolicies(t *testing.T) {
	cat := &fakeCatalog{offerings: []domain.Offering{
		{ID: "router", Name: "Wifi 6 Router", Categories: []string{"Devices"}, Available: true},
		{ID: "line", Name: "Line", Categories: []string{"Internet"}, Available: true},
	}}
	needs := domain.Policy{ID: "n", Status: domain.StatusActive, Rules: []domain.Rule{{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "Wifi 6 Router"}, Target: domain.Selector{Category: "Internet"}}}}
	off := needs
	off.ID, off.Status = "off", domain.StatusInactive
	c := usecase.NewConfigurator(newRepo(needs, off), cat)

	vs, err := c.Check(context.Background(), []domain.Item{{OfferingID: "router", Quantity: 1}})
	require.NoError(t, err)
	require.Len(t, vs, 1, "the Inactive copy of the policy is not evaluated")
	assert.Equal(t, "n", vs[0].PolicyID)

	vs, err = c.Check(context.Background(), []domain.Item{{OfferingID: "router", Quantity: 1}, {OfferingID: "line", Quantity: 1}})
	require.NoError(t, err)
	assert.Empty(t, vs)
}

func TestConfigurator_RefusesAMalformedConfigurationBeforeReadingAnything(t *testing.T) {
	cat := &fakeCatalog{}
	c := usecase.NewConfigurator(newRepo(), cat)
	many := make([]domain.Item, usecase.MaxItems+1)
	for i := range many {
		many[i] = domain.Item{OfferingID: "x", Quantity: 1}
	}
	for name, tc := range map[string]struct {
		items []domain.Item
		want  string
	}{
		"no items":     {nil, "1 to 200 items"},
		"too many":     {many, "1 to 200 items"},
		"no id":        {[]domain.Item{{Quantity: 1}}, "configurationItem[0].productOffering.id"},
		"long id":      {[]domain.Item{{OfferingID: strings.Repeat("a", usecase.MaxIDLen+1), Quantity: 1}}, "productOffering.id"},
		"zero qty":     {[]domain.Item{{OfferingID: "a", Quantity: 1}, {OfferingID: "b"}}, "configurationItem[1].quantity"},
		"negative qty": {[]domain.Item{{OfferingID: "a", Quantity: -1}}, "quantity"},
		"huge qty":     {[]domain.Item{{OfferingID: "a", Quantity: domain.MaxQuantity + 1}}, "quantity"},
	} {
		_, err := c.Check(context.Background(), tc.items)
		require.ErrorIs(t, err, domain.ErrInvalid, name)
		assert.Contains(t, err.Error(), tc.want, name)
	}
	assert.Zero(t, cat.calls)

	// The limits are admitted.
	ok := []domain.Item{{OfferingID: strings.Repeat("a", usecase.MaxIDLen), Quantity: domain.MaxQuantity}}
	_, err := c.Check(context.Background(), ok)
	require.NoError(t, err)
	_, err = c.Check(context.Background(), many[:usecase.MaxItems])
	require.NoError(t, err)
}

func TestConfigurator_FailsWhenACollaboratorFails(t *testing.T) {
	items := []domain.Item{{OfferingID: "a", Quantity: 1}}
	_, err := usecase.NewConfigurator(newRepo(), &fakeCatalog{err: domain.ErrDependency}).Check(context.Background(), items)
	assert.ErrorIs(t, err, domain.ErrDependency)

	r := newRepo()
	r.failOn = "ListActive"
	_, err = usecase.NewConfigurator(r, &fakeCatalog{}).Check(context.Background(), items)
	require.ErrorIs(t, err, errBoom)
	assert.NotErrorIs(t, err, domain.ErrDependency, "a policy store failure is an internal error, not the catalog's")
}

func TestPolicies_WarnAboutReferencesTheCatalogLacks(t *testing.T) {
	r := newRepo(domain.Policy{ID: "a", Name: "n", Status: domain.StatusActive, Rules: []domain.Rule{rule()}})
	typo := domain.Rule{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "A"}, Target: domain.Selector{Offering: "Typo"}}
	p := policies(r)

	_, warns, err := p.Create(context.Background(), domain.Policy{Name: "p", Rules: []domain.Rule{rule(), typo}})
	require.NoError(t, err)
	assert.Equal(t, []string{`policyRule[1].target: the catalog has no offering "Typo"`}, warns)
	assert.Len(t, r.policies, 2, "a policy with an unknown reference is still stored")

	_, warns, err = p.Patch(context.Background(), "a", ports.PolicyPatch{Rules: &[]domain.Rule{typo}})
	require.NoError(t, err)
	assert.Len(t, warns, 1)

	_, warns, err = p.Patch(context.Background(), "a", ports.PolicyPatch{Rules: &[]domain.Rule{rule()}})
	require.NoError(t, err)
	assert.Empty(t, warns)
}

func TestPolicies_CatalogDownIsAWarningNotAFailure(t *testing.T) {
	r := newRepo()
	cat := &fakeCatalog{err: domain.ErrDependency}
	p := usecase.NewPolicies(r, cat, func() string { return "new-id" }, func() time.Time { return t0 })
	_, warns, err := p.Create(context.Background(), domain.Policy{Name: "p", Rules: []domain.Rule{rule()}})
	require.NoError(t, err)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "catalog is unavailable")
	assert.Len(t, r.policies, 1)
}

// hungCatalog blocks until its context ends, like a catalog that never answers.
type hungCatalog struct{}

func (hungCatalog) Offerings(ctx context.Context) ([]domain.Offering, error) {
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %w", domain.ErrDependency, ctx.Err())
	case <-time.After(30 * time.Second):
		return nil, errBoom
	}
}

func TestPolicies_HungCatalogAnswersWithinTheWarningDeadline(t *testing.T) {
	r := newRepo()
	p := usecase.NewPolicies(r, hungCatalog{}, func() string { return "new-id" }, func() time.Time { return t0 })
	bound := usecase.WarningDeadline + time.Second

	start := time.Now()
	_, warns, err := p.Create(context.Background(), domain.Policy{Name: "p", Rules: []domain.Rule{rule()}})
	require.NoError(t, err)
	assert.Less(t, time.Since(start), bound, "create waited for the catalog")
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "did not answer in time")
	assert.Len(t, r.policies, 1, "the write is stored")

	start = time.Now()
	name := "q"
	_, warns, err = p.Patch(context.Background(), "new-id", ports.PolicyPatch{Name: &name})
	require.NoError(t, err)
	assert.Less(t, time.Since(start), bound, "patch waited for the catalog")
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "did not answer in time")
}

func TestPolicies_CallerCancelIsNotReportedAsSlowCatalog(t *testing.T) {
	r := newRepo()
	p := usecase.NewPolicies(r, hungCatalog{}, func() string { return "new-id" }, func() time.Time { return t0 })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, warns, err := p.Create(ctx, domain.Policy{Name: "p", Rules: []domain.Rule{rule()}})
	require.NoError(t, err)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "catalog is unavailable")
}
