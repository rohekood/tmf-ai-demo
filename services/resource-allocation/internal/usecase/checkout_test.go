package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
	"tmf/services/resource-allocation/internal/usecase"
)

// poolRepo serves a fixed pool list (or an error) to Pools.
type poolRepo struct {
	ports.Inventory // unused methods panic
	pools           []domain.Pool
	err             error
}

func (p poolRepo) Pools(context.Context) ([]domain.Pool, error) { return p.pools, p.err }

func stocked(spec string, total, allocated int) domain.Pool {
	return domain.Pool{SpecificationID: spec, Total: total, Allocated: allocated}
}

func TestCheckCapacity(t *testing.T) {
	full := []domain.Pool{stocked("RS_PORT", 8, 7), stocked("RS_VLAN", 8, 0), stocked("RS_ONT", 1, 0)}
	for name, tc := range map[string]struct {
		pools []domain.Pool
		short []string
	}{
		"every pool has a free resource": {full, nil},
		"one pool is exhausted":          {[]domain.Pool{stocked("RS_PORT", 8, 8), stocked("RS_VLAN", 8, 0), stocked("RS_ONT", 8, 0)}, []string{"RS_PORT"}},
		"several pools are exhausted, in plan order": {
			[]domain.Pool{stocked("RS_ONT", 0, 0), stocked("RS_VLAN", 2, 2), stocked("RS_PORT", 8, 0)}, []string{"RS_VLAN", "RS_ONT"}},
		"a pool of the plan is missing": {[]domain.Pool{stocked("RS_PORT", 8, 0), stocked("RS_ONT", 8, 0)}, []string{"RS_VLAN"}},
		"no pools":                      {nil, []string{"RS_PORT", "RS_VLAN", "RS_ONT"}},
		"a pool outside the plan is ignored": {
			append([]domain.Pool{stocked("RS_OTHER", 0, 0)}, full...), nil},
	} {
		t.Run(name, func(t *testing.T) {
			svc := usecase.New(nil, nil, nil, poolRepo{pools: tc.pools})

			v, err := svc.CheckCapacity(context.Background())

			require.NoError(t, err)
			assert.Equal(t, tc.short, v.Short)
			assert.Equal(t, len(tc.short) == 0, v.Granted())
		})
	}
}

func TestCheckCapacity_ReadFailureIsReturned(t *testing.T) {
	svc := usecase.New(nil, nil, nil, poolRepo{err: errBoom})

	_, err := svc.CheckCapacity(context.Background())

	assert.ErrorIs(t, err, errBoom)
}

// namedPool serves Pool for one specification and ErrNotFound for any other.
type namedPool struct {
	ports.Inventory // unused methods panic
	pool            domain.Pool
	err             error
	asked           []string
}

func (n *namedPool) Pool(_ context.Context, id string) (domain.Pool, error) {
	n.asked = append(n.asked, id)
	if n.err != nil {
		return domain.Pool{}, n.err
	}
	if id != n.pool.SpecificationID {
		return domain.Pool{}, domain.ErrNotFound
	}
	return n.pool, nil
}

func TestPoolCapacity(t *testing.T) {
	repo := &namedPool{pool: stocked("RS_PORT", 8, 3)}
	svc := usecase.New(nil, nil, nil, repo)

	for _, typ := range []string{"OLT_PORT", "GPON_PORT"} {
		c, err := svc.PoolCapacity(context.Background(), typ)

		require.NoError(t, err)
		assert.Equal(t, domain.Capacity{Total: 8, Used: 3, Free: 5}, c, typ)
	}
	assert.Equal(t, []string{"RS_PORT", "RS_PORT"}, repo.asked)
}

// A resource type no pool serves, and a pool that does not exist, have no capacity: zero, not an error.
func TestPoolCapacity_NoPoolIsZero(t *testing.T) {
	repo := &namedPool{pool: stocked("RS_VLAN", 8, 0)}
	svc := usecase.New(nil, nil, nil, repo)

	c, err := svc.PoolCapacity(context.Background(), "VLAN")
	require.NoError(t, err)
	assert.Equal(t, domain.Capacity{}, c)
	assert.Empty(t, repo.asked, "an unknown type reads no pool")

	c, err = svc.PoolCapacity(context.Background(), "OLT_PORT")
	require.NoError(t, err)
	assert.Equal(t, domain.Capacity{}, c, "RS_PORT is not in the repo")
}

func TestPoolCapacity_ReadFailureIsReturned(t *testing.T) {
	svc := usecase.New(nil, nil, nil, &namedPool{err: errBoom})

	_, err := svc.PoolCapacity(context.Background(), "OLT_PORT")

	assert.ErrorIs(t, err, errBoom)
}
