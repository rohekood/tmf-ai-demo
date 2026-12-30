// Package usecase holds the application services of the Product Configurator.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"
)

// Policies manages the policy store.
type Policies struct {
	repo    ports.PolicyRepository
	catalog ports.Catalog
	newID   func() string
	now     func() time.Time
}

var _ ports.Policies = (*Policies)(nil)

// NewPolicies returns the policy use case; the catalog is read to warn about unknown references,
// newID makes policy ids and now stamps them.
func NewPolicies(repo ports.PolicyRepository, catalog ports.Catalog, newID func() string, now func() time.Time) *Policies {
	return &Policies{repo: repo, catalog: catalog, newID: newID, now: now}
}

// WarningDeadline bounds the whole catalog check after a policy write (both catalog RPCs
// together; each RPC alone may take rpc.Timeout, 5s). The row is already stored, so a slow catalog
// must not hold up the answer: on the deadline the answer carries a "not checked" warning.
const WarningDeadline = 2 * time.Second

// warnings checks the rule references against the catalog. A policy is still stored when the
// catalog lacks a name (the catalog may gain the offering later, and writing policies must not
// depend on the catalog being up), so the answer is a list of warnings, not an error.
func (u *Policies) warnings(ctx context.Context, rules []domain.Rule) []string {
	cctx, cancel := context.WithTimeout(ctx, WarningDeadline)
	defer cancel()
	offerings, err := u.catalog.Offerings(cctx)
	if err != nil {
		if errors.Is(cctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			slog.WarnContext(ctx, "policy references not checked: catalog too slow", "deadline", WarningDeadline)
			return []string{"the catalog did not answer in time: the offerings and categories named by the rules were not checked"}
		}
		slog.WarnContext(ctx, "policy references not checked: catalog unavailable", "error", err)
		return []string{"the catalog is unavailable: the offerings and categories named by the rules were not checked"}
	}
	return domain.UnknownReferences(rules, offerings)
}

// Create stores a new policy: the id, the version (1) and the timestamps are the service's; a
// policy without a status is Active. The warnings name rule references the catalog lacks.
func (u *Policies) Create(ctx context.Context, p domain.Policy) (domain.Policy, []string, error) {
	if p.Status == "" {
		p.Status = domain.StatusActive
	}
	if err := p.Validate(); err != nil {
		return domain.Policy{}, nil, err
	}
	now := u.now().UTC()
	p.ID, p.Version, p.CreatedAt, p.UpdatedAt = u.newID(), 1, now, now
	if err := u.repo.Create(ctx, p); err != nil {
		return domain.Policy{}, nil, fmt.Errorf("create policy: %w", err)
	}
	return p, u.warnings(ctx, p.Rules), nil
}

// Get returns one policy.
func (u *Policies) Get(ctx context.Context, id string) (domain.Policy, error) {
	return u.repo.Get(ctx, id)
}

// List returns a page of policies, optionally of one status.
func (u *Policies) List(ctx context.Context, status string, offset, limit int) ([]domain.Policy, error) {
	if status != "" && status != domain.StatusActive && status != domain.StatusInactive {
		return nil, fmt.Errorf("%w: lifecycleStatus must be %s or %s", domain.ErrInvalid, domain.StatusActive, domain.StatusInactive)
	}
	return u.repo.List(ctx, status, offset, limit)
}

// Patch changes the given fields and bumps the version. The patched policy is validated like a
// new one, so a patch cannot leave an unusable policy behind. The warnings name rule references
// the catalog lacks.
func (u *Policies) Patch(ctx context.Context, id string, patch ports.PolicyPatch) (domain.Policy, []string, error) {
	p, err := u.repo.Get(ctx, id)
	if err != nil {
		return domain.Policy{}, nil, err
	}
	if patch.Name != nil {
		p.Name = *patch.Name
	}
	if patch.Description != nil {
		p.Description = *patch.Description
	}
	if patch.Status != nil {
		p.Status = *patch.Status
	}
	if patch.Rules != nil {
		p.Rules = *patch.Rules
	}
	if err := p.Validate(); err != nil {
		return domain.Policy{}, nil, err
	}
	p.Version++
	p.UpdatedAt = u.now().UTC()
	if err := u.repo.Update(ctx, p); err != nil {
		return domain.Policy{}, nil, err
	}
	return p, u.warnings(ctx, p.Rules), nil
}

// Delete removes a policy.
func (u *Policies) Delete(ctx context.Context, id string) error { return u.repo.Delete(ctx, id) }
