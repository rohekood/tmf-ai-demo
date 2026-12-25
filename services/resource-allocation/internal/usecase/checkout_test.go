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

// poolRepo serves a fixed pool list (or an error) to ListPools.
type poolRepo struct {
	ports.Repository // unused methods panic
	pools            []domain.Pool
	err              error
}

func (p poolRepo) ListPools(context.Context) ([]domain.Pool, error) { return p.pools, p.err }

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
			svc := usecase.New(poolRepo{pools: tc.pools}, nil, nil)

			v, err := svc.CheckCapacity(context.Background())

			require.NoError(t, err)
			assert.Equal(t, tc.short, v.Short)
			assert.Equal(t, len(tc.short) == 0, v.Granted())
		})
	}
}

func TestCheckCapacity_ReadFailureIsReturned(t *testing.T) {
	svc := usecase.New(poolRepo{err: errBoom}, nil, nil)

	_, err := svc.CheckCapacity(context.Background())

	assert.ErrorIs(t, err, errBoom)
}
