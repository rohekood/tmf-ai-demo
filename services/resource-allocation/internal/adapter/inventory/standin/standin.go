// Package standin is the stand-in network inventory: a test double for the OSS system behind
// ports.Inventory, for tests and staging only. Its pools are the pool_items rows of the service's
// own database, which an operator maintains through the pool API (or the fixture DefaultPools
// loads), and a reservation is a row marked as held by an order item. Unlike an external
// inventory it commits with the order's database transaction: Reserve and Release must run in it.
// The contract it stands in for is docs/interfaces/external/network-inventory.md, whose section
// 11 lists what it does not do.
package standin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
)

// Repo is the pool part of the service's repository, which the stand-in is built on.
type Repo interface {
	ports.PoolAdmin
	ListPools(ctx context.Context) ([]domain.Pool, error)
	GetPool(ctx context.Context, specificationID string) (domain.Pool, error)
	// Allocate is idempotent on the item UID.
	Allocate(ctx context.Context, itemUID, specificationID string, now time.Time) (domain.Allocation, error)
	ReleaseResources(ctx context.Context, itemUIDs []string) error
}

// StandIn implements ports.Inventory, and ports.PoolAdmin, over the service's pool tables.
type StandIn struct {
	// PoolAdmin is the pool administration, which the stand-in offers as it is.
	ports.PoolAdmin
	repo Repo
	now  func() time.Time
}

var (
	_ ports.Inventory = (*StandIn)(nil)
	_ ports.PoolAdmin = (*StandIn)(nil)
)

// New returns a stand-in inventory over the repository's pools.
func New(repo Repo) *StandIn { return &StandIn{PoolAdmin: repo, repo: repo, now: time.Now} }

// Pools reads every pool, without a lock.
func (s *StandIn) Pools(ctx context.Context) ([]domain.Pool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.repo.ListPools(ctx)
}

// Pool reads one pool, without a lock.
func (s *StandIn) Pool(ctx context.Context, specificationID string) (domain.Pool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Pool{}, err
	}
	return s.repo.GetPool(ctx, specificationID)
}

// Reserve takes the first free resource of the pool for the key, in the context's transaction.
func (s *StandIn) Reserve(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
	if err := ctx.Err(); err != nil {
		return domain.Allocation{}, err
	}
	if err := r.Validate(); err != nil {
		return domain.Allocation{}, err
	}
	if !domain.IsCanonicalUUID(r.Key) {
		return domain.Allocation{}, fmt.Errorf("%w: the stand-in reserves for an order item, whose key is a UUID, not %q", domain.ErrInvalidRequest, r.Key)
	}
	return s.repo.Allocate(ctx, r.Key, r.SpecificationID, s.now().UTC())
}

// Release frees the resources the keys hold, in the context's transaction.
func (s *StandIn) Release(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.repo.ReleaseResources(ctx, keys)
}

// PoolSeed is the fixture stock of one pool.
type PoolSeed struct {
	SpecificationID string
	Values          []string
}

// DefaultPools is the fixture stock of the stand-in: 8 access ports, 8 VLAN ids and 8 ONTs, what
// migration 000001 used to seed; seeding it is now an explicit choice of the stand-in's operator.
func DefaultPools() []PoolSeed {
	pools := []PoolSeed{{SpecificationID: "RS_PORT"}, {SpecificationID: "RS_VLAN"}, {SpecificationID: "RS_ONT"}}
	for n := 1; n <= 8; n++ {
		pools[0].Values = append(pools[0].Values, "OLT-01/1/"+strconv.Itoa(n))
		pools[1].Values = append(pools[1].Values, strconv.Itoa(99+n))
		pools[2].Values = append(pools[2].Values, fmt.Sprintf("ONT-%04d", n))
	}
	return pools
}

// Seed loads DefaultPools when no pool has any resource: a database that has stock already (the
// migrations used to seed it, an operator may have edited it) is left as it is. It reports
// whether it loaded anything.
func (s *StandIn) Seed(ctx context.Context, tm ports.TransactionManager) (bool, error) {
	seeds := DefaultPools()
	for _, p := range seeds {
		_, total, err := s.repo.ListPoolResources(ctx, p.SpecificationID, domain.PoolResourceFilter{Limit: 1})
		if err != nil {
			return false, fmt.Errorf("failed to read the pool of %s: %w", p.SpecificationID, err)
		}
		if total > 0 {
			return false, nil
		}
	}
	err := tm.Run(ctx, func(ctx context.Context) error {
		for _, p := range seeds {
			for _, v := range p.Values {
				// Another replica seeding at the same moment adds the same values.
				if _, err := s.repo.AddPoolResource(ctx, p.SpecificationID, v); err != nil && !errors.Is(err, domain.ErrConflict) {
					return fmt.Errorf("failed to seed %s in the pool of %s: %w", v, p.SpecificationID, err)
				}
			}
		}
		return nil
	})
	return err == nil, err
}
