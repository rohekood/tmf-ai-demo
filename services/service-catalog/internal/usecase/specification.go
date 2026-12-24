// Package usecase implements the service catalog's operations on ServiceSpecifications.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
)

// SpecificationUseCase creates, reads, patches, lists and deletes ServiceSpecifications. Every
// write runs in one transaction together with the checks that read other specifications.
type SpecificationUseCase struct {
	repo   ports.SpecificationRepository
	tm     ports.TransactionManager
	events ports.EventPublisher
	now    func() time.Time
	newID  func() string
}

// Option adjusts a SpecificationUseCase; tests use them to fix the clock and the ids.
type Option func(*SpecificationUseCase)

// WithClock replaces the clock that stamps lastUpdate.
func WithClock(now func() time.Time) Option { return func(u *SpecificationUseCase) { u.now = now } }

// WithIDGenerator replaces the generator of new specification ids (random UUIDs by default).
func WithIDGenerator(f func() string) Option { return func(u *SpecificationUseCase) { u.newID = f } }

var _ ports.SpecificationService = (*SpecificationUseCase)(nil)

// NewSpecificationUseCase returns the use case over repo, writing through tm. Every successful
// write records its event through events in the same transaction.
func NewSpecificationUseCase(repo ports.SpecificationRepository, tm ports.TransactionManager, events ports.EventPublisher, opts ...Option) *SpecificationUseCase {
	u := &SpecificationUseCase{repo: repo, tm: tm, events: events, now: time.Now, newID: uuid.NewString}
	for _, o := range opts {
		o(u)
	}
	return u
}

// Create stores a new specification and records evt.service.specification.created. The id is always assigned here (TMF treats it as read-only),
// so a client-supplied one is ignored.
func (u *SpecificationUseCase) Create(ctx context.Context, spec domain.ServiceSpecification) (*domain.ServiceSpecification, error) {
	spec.ApplyDefaults()
	spec.ID = u.newID()
	spec.LastUpdate = u.now().UTC()
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	err := u.tm.Run(ctx, func(ctx context.Context) error {
		if len(spec.Relationships) > 0 {
			if err := u.repo.LockWrites(ctx); err != nil {
				return err
			}
		}
		if err := u.checkRelationships(ctx, &spec); err != nil {
			return err
		}
		if err := u.repo.Create(ctx, &spec); err != nil {
			return err
		}
		return u.events.PublishSpecificationCreated(ctx, spec)
	})
	if err != nil {
		return nil, err
	}
	return &spec, nil
}

// Get returns one specification with its characteristics and relationships.
func (u *SpecificationUseCase) Get(ctx context.Context, id string) (*domain.ServiceSpecification, error) {
	return u.repo.Get(ctx, id)
}

// List returns one page of the specifications that match filter and the number that match.
func (u *SpecificationUseCase) List(ctx context.Context, filter ports.ListFilter) ([]*domain.ServiceSpecification, int, error) {
	return u.repo.List(ctx, filter)
}

// Patch applies a merge patch. The type is fixed, and the result must be a valid specification
// whose relationships point at existing ones without closing a dependency cycle.
func (u *SpecificationUseCase) Patch(ctx context.Context, id string, patch domain.SpecificationPatch) (*domain.ServiceSpecification, error) {
	var updated domain.ServiceSpecification
	err := u.tm.Run(ctx, func(ctx context.Context) error {
		// Held before the read, so the patch applies to the row as it is when the lock is won
		// (no lost update) and the cycle check sees every earlier commit.
		if err := u.repo.LockWrites(ctx); err != nil {
			return err
		}
		current, err := u.repo.Get(ctx, id)
		if err != nil {
			return err
		}
		if patch.Type != nil && *patch.Type != current.Type {
			return &domain.ValidationError{Message: "@type cannot be changed"}
		}
		updated = patch.Apply(*current)
		updated.LastUpdate = u.now().UTC()
		if err := updated.Validate(); err != nil {
			return err
		}
		if err := u.checkRelationships(ctx, &updated); err != nil {
			return err
		}
		if err := u.repo.Update(ctx, &updated); err != nil {
			return err
		}
		return u.events.PublishSpecificationUpdated(ctx, updated)
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// Delete removes a specification and its relationships; one that other specifications still
// relate to is refused (domain.ErrInUse).
func (u *SpecificationUseCase) Delete(ctx context.Context, id string) error {
	return u.tm.Run(ctx, func(ctx context.Context) error {
		if err := u.repo.Delete(ctx, id); err != nil {
			return err
		}
		return u.events.PublishSpecificationDeleted(ctx, id, u.now().UTC())
	})
}

// checkRelationships requires every relationship target to exist, applies the type rule between
// the two ends and refuses a dependency that leads back to spec.
func (u *SpecificationUseCase) checkRelationships(ctx context.Context, spec *domain.ServiceSpecification) error {
	for i, rel := range spec.Relationships {
		target, err := u.repo.Get(ctx, rel.ID)
		if errors.Is(err, domain.ErrNotFound) {
			return &domain.ValidationError{Message: fmt.Sprintf("serviceSpecRelationship[%d]: specification %q does not exist", i, rel.ID)}
		}
		if err != nil {
			return err
		}
		if err := spec.CheckRelationshipTarget(*target); err != nil {
			return err
		}
		if rel.RelationshipType != domain.RelDependency {
			continue
		}
		cyclic, err := u.dependsOn(ctx, target, spec.ID, map[string]bool{})
		if err != nil {
			return err
		}
		if cyclic {
			return &domain.ValidationError{Message: fmt.Sprintf("serviceSpecRelationship[%d]: %q already depends on this specification, which would make a dependency cycle", i, rel.ID)}
		}
	}
	return nil
}

// dependsOn reports whether from reaches goal through dependency relationships.
func (u *SpecificationUseCase) dependsOn(ctx context.Context, from *domain.ServiceSpecification, goal string, visited map[string]bool) (bool, error) {
	visited[from.ID] = true
	for _, rel := range from.Relationships {
		if rel.RelationshipType != domain.RelDependency {
			continue
		}
		if rel.ID == goal {
			return true, nil
		}
		if visited[rel.ID] {
			continue
		}
		next, err := u.repo.Get(ctx, rel.ID)
		if err != nil {
			return false, err
		}
		found, err := u.dependsOn(ctx, next, goal, visited)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}
