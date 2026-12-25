// Package usecase holds the application services of the Product Configurator.
package usecase

import (
	"context"
	"fmt"
	"time"

	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"
)

// Policies manages the policy store.
type Policies struct {
	repo  ports.PolicyRepository
	newID func() string
	now   func() time.Time
}

var _ ports.Policies = (*Policies)(nil)

// NewPolicies returns the policy use case; newID makes policy ids and now stamps them.
func NewPolicies(repo ports.PolicyRepository, newID func() string, now func() time.Time) *Policies {
	return &Policies{repo: repo, newID: newID, now: now}
}

// Create stores a new policy: the id, the version (1) and the timestamps are the service's; a
// policy without a status is Active.
func (u *Policies) Create(ctx context.Context, p domain.Policy) (domain.Policy, error) {
	if p.Status == "" {
		p.Status = domain.StatusActive
	}
	if err := p.Validate(); err != nil {
		return domain.Policy{}, err
	}
	now := u.now().UTC()
	p.ID, p.Version, p.CreatedAt, p.UpdatedAt = u.newID(), 1, now, now
	if err := u.repo.Create(ctx, p); err != nil {
		return domain.Policy{}, fmt.Errorf("create policy: %w", err)
	}
	return p, nil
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
// new one, so a patch cannot leave an unusable policy behind.
func (u *Policies) Patch(ctx context.Context, id string, patch ports.PolicyPatch) (domain.Policy, error) {
	p, err := u.repo.Get(ctx, id)
	if err != nil {
		return domain.Policy{}, err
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
		return domain.Policy{}, err
	}
	p.Version++
	p.UpdatedAt = u.now().UTC()
	if err := u.repo.Update(ctx, p); err != nil {
		return domain.Policy{}, err
	}
	return p, nil
}

// Delete removes a policy.
func (u *Policies) Delete(ctx context.Context, id string) error { return u.repo.Delete(ctx, id) }
