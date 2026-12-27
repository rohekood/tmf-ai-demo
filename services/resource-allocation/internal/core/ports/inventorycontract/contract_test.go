package inventorycontract_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
	"tmf/services/resource-allocation/internal/core/ports/inventorycontract"
)

var errBoom = errors.New("boom")

// mem is a correct in-memory inventory: the reference the contract is checked against.
type mem struct {
	mu    sync.Mutex
	pools map[string][]string // specification -> its resources' values
	held  map[string]domain.Allocation
	spec  map[string]string // key -> specification
}

func newMem() *mem {
	return &mem{
		pools: map[string][]string{"RS_PORT": {"p1", "p2", "p3"}, "RS_EMPTY": nil},
		held:  map[string]domain.Allocation{},
		spec:  map[string]string{},
	}
}

var _ ports.Inventory = (*mem)(nil)

func (m *mem) pool(spec string) (domain.Pool, bool) {
	values, ok := m.pools[spec]
	if !ok {
		return domain.Pool{}, false
	}
	p := domain.Pool{SpecificationID: spec, Total: len(values)}
	for _, s := range m.spec {
		if s == spec {
			p.Allocated++
		}
	}
	return p, true
}

func (m *mem) Pools(ctx context.Context) ([]domain.Pool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.Pool
	for spec := range m.pools {
		p, _ := m.pool(spec)
		out = append(out, p)
	}
	return out, nil
}

func (m *mem) Pool(ctx context.Context, spec string) (domain.Pool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Pool{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.pool(spec)
	if !ok {
		return domain.Pool{}, domain.ErrNotFound
	}
	return p, nil
}

func (m *mem) Reserve(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
	if err := ctx.Err(); err != nil {
		return domain.Allocation{}, err
	}
	if err := r.Validate(); err != nil {
		return domain.Allocation{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if a, ok := m.held[r.Key]; ok {
		return a, nil
	}
	inUse := map[string]bool{}
	for k, a := range m.held {
		if m.spec[k] == r.SpecificationID {
			inUse[a.Value] = true
		}
	}
	for _, v := range m.pools[r.SpecificationID] {
		if !inUse[v] {
			a := domain.Allocation{ID: "id-" + v, Value: v}
			m.held[r.Key], m.spec[r.Key] = a, r.SpecificationID
			return a, nil
		}
	}
	return domain.Allocation{}, domain.ErrPoolExhausted
}

func (m *mem) Release(ctx context.Context, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.held, k)
		delete(m.spec, k)
	}
	return nil
}

var fixture = inventorycontract.Fixture{Stocked: "RS_PORT", Exhausted: "RS_EMPTY", Unknown: "RS_NONE"}

func TestCheck_ACorrectInventoryConforms(t *testing.T) {
	m := newMem()

	assert.Empty(t, inventorycontract.Check(context.Background(), m, fixture))
	assert.Empty(t, m.held, "the check leaves nothing reserved")
	inventorycontract.Run(t, m, fixture)
}

func TestCheck_TheOptionalRulesAreSkippedWhenTheFixtureLeavesThemOut(t *testing.T) {
	// An adapter that is wrong exactly where the skipped rules look.
	a := &adapter{mem: newMem()}
	a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
		if r.SpecificationID == "RS_EMPTY" {
			return domain.Allocation{ID: "x", Value: "x"}, nil
		}
		return a.mem.Reserve(ctx, r)
	}
	a.pool = func(ctx context.Context, spec string) (domain.Pool, error) {
		if spec == "RS_NONE" {
			return domain.Pool{}, errBoom
		}
		return a.mem.Pool(ctx, spec)
	}

	assert.Empty(t, inventorycontract.Check(context.Background(), a, inventorycontract.Fixture{Stocked: "RS_PORT"}))
	assert.NotEmpty(t, inventorycontract.Check(context.Background(), a, fixture))
}

// adapter wraps a correct inventory and lets a test break one method.
type adapter struct {
	*mem
	pools   func(ctx context.Context) ([]domain.Pool, error)
	pool    func(ctx context.Context, spec string) (domain.Pool, error)
	reserve func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error)
	release func(ctx context.Context, keys []string) error
}

func (a *adapter) Pools(ctx context.Context) ([]domain.Pool, error) {
	if a.pools != nil {
		return a.pools(ctx)
	}
	return a.mem.Pools(ctx)
}

func (a *adapter) Pool(ctx context.Context, spec string) (domain.Pool, error) {
	if a.pool != nil {
		return a.pool(ctx, spec)
	}
	return a.mem.Pool(ctx, spec)
}

func (a *adapter) Reserve(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
	if a.reserve != nil {
		return a.reserve(ctx, r)
	}
	return a.mem.Reserve(ctx, r)
}

func (a *adapter) Release(ctx context.Context, keys []string) error {
	if a.release != nil {
		return a.release(ctx, keys)
	}
	return a.mem.Release(ctx, keys)
}

// Each rule of the contract has an adapter that breaks it, and the check names the rule.
func TestCheck_EveryRuleCatchesABrokenAdapter(t *testing.T) {
	for name, tc := range map[string]struct {
		break_ func(a *adapter)
		want   string
	}{
		"Pool fails": {func(a *adapter) {
			a.pool = func(context.Context, string) (domain.Pool, error) { return domain.Pool{}, errBoom }
		}, "Pool of the stocked specification RS_PORT failed"},
		"Pool answers another specification": {func(a *adapter) {
			a.pool = func(ctx context.Context, s string) (domain.Pool, error) {
				p, err := a.mem.Pool(ctx, s)
				p.SpecificationID = "RS_OTHER"
				return p, err
			}
		}, "pool of the specification asked for"},
		"Pool counts more allocated than the total": {func(a *adapter) {
			a.pool = func(ctx context.Context, s string) (domain.Pool, error) {
				p, err := a.mem.Pool(ctx, s)
				p.Allocated = p.Total + 1
				return p, err
			}
		}, "0 <= Allocated <= Total"},
		"Pool counts a negative total": {func(a *adapter) {
			a.pool = func(ctx context.Context, s string) (domain.Pool, error) {
				p, err := a.mem.Pool(ctx, s)
				p.Total = -1
				return p, err
			}
		}, "0 <= Allocated <= Total"},
		"the stocked pool has too few free resources": {func(a *adapter) { a.mem.pools["RS_PORT"] = []string{"only"} }, "needs 2 free resources"},
		"Pools fails": {func(a *adapter) {
			a.pools = func(context.Context) ([]domain.Pool, error) { return nil, errBoom }
		}, "Pools failed"},
		"Pools omits the pool": {func(a *adapter) {
			a.pools = func(context.Context) ([]domain.Pool, error) { return nil, nil }
		}, "Pools must list the pool that Pool reads"},
		"Pools disagrees with Pool": {func(a *adapter) {
			a.pools = func(ctx context.Context) ([]domain.Pool, error) {
				ps, err := a.mem.Pools(ctx)
				for i := range ps {
					ps[i].Total += 5
				}
				return ps, err
			}
		}, "Pools must list the pool that Pool reads"},
		"Reserve fails": {func(a *adapter) {
			a.reserve = func(context.Context, domain.ReserveRequest) (domain.Allocation, error) {
				return domain.Allocation{}, errBoom
			}
		}, "Reserve in a stocked pool failed"},
		"Reserve answers no resource": {func(a *adapter) {
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				got, err := a.mem.Reserve(ctx, r)
				got.Value = ""
				return got, err
			}
		}, "needs the resource's id and value"},
		"Reserve takes nothing": {func(a *adapter) {
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				if r.Key == "" || r.SpecificationID == "" {
					return domain.Allocation{}, domain.ErrInvalidRequest
				}
				return domain.Allocation{ID: "x" + r.Key, Value: "v" + r.Key}, nil
			}
		}, "a reservation takes one resource"},
		"Reserve is not idempotent on the key": {func(a *adapter) {
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				r.Key += fmt.Sprint(len(a.held)) // every call is a new key
				return a.mem.Reserve(ctx, r)
			}
		}, "the same key must give the first reservation"},
		"a repeated key takes another resource": {func(a *adapter) {
			calls := map[string]int{}
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				calls[r.Key]++
				first, err := a.mem.Reserve(ctx, r)
				if calls[r.Key] > 1 && err == nil {
					// Takes a second resource for the repeat but answers the first one.
					_, _ = a.mem.Reserve(ctx, domain.ReserveRequest{Key: r.Key + "-again", SpecificationID: r.SpecificationID})
				}
				return first, err
			}
		}, "a repeated key takes nothing more"},
		"two keys share a resource": {func(a *adapter) {
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				got, err := a.mem.Reserve(ctx, r)
				got.ID, got.Value = "same", "same"
				return got, err
			}
		}, "two keys must hold two resources"},
		"Release fails": {func(a *adapter) {
			a.release = func(ctx context.Context, keys []string) error {
				if len(keys) == 1 {
					return errBoom
				}
				return a.mem.Release(ctx, keys)
			}
		}, "Release failed"},
		"Release frees nothing": {func(a *adapter) {
			a.release = func(ctx context.Context, keys []string) error { return ctx.Err() }
		}, "Release gives the key's resource back"},
		"Release of a key that holds nothing is an error": {func(a *adapter) {
			a.release = func(ctx context.Context, keys []string) error {
				for _, k := range keys {
					if _, ok := a.held[k]; !ok {
						return errBoom
					}
				}
				return a.mem.Release(ctx, keys)
			}
		}, "must be idempotent and ignore a key that holds nothing"},
		"Release of a released key frees another resource": {func(a *adapter) {
			a.release = func(ctx context.Context, keys []string) error {
				if err := a.mem.Release(ctx, keys); err != nil {
					return err
				}
				// Every call also frees one other held key.
				a.mu.Lock()
				defer a.mu.Unlock()
				for k := range a.held {
					if k != keys[0] {
						delete(a.held, k)
						delete(a.spec, k)
						break
					}
				}
				return nil
			}
		}, "Release of a released key frees nothing more"},
		"Release of no key fails": {func(a *adapter) {
			a.release = func(ctx context.Context, keys []string) error {
				if len(keys) == 0 {
					return errBoom
				}
				return a.mem.Release(ctx, keys)
			}
		}, "Release of no key must not fail"},
		"a released resource is never handed out again": {func(a *adapter) {
			released := false
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				if _, repeat := a.held[r.Key]; released && !repeat && r.Key != "" && r.SpecificationID == "RS_PORT" {
					return domain.Allocation{}, domain.ErrPoolExhausted // the freed resource is lost
				}
				return a.mem.Reserve(ctx, r)
			}
			a.release = func(ctx context.Context, keys []string) error {
				released = true
				return a.mem.Release(ctx, keys)
			}
		}, "must be reservable again"},
		"Release of two keys fails": {func(a *adapter) {
			a.release = func(ctx context.Context, keys []string) error {
				if len(keys) == 2 {
					_, first := a.held[keys[0]]
					if _, second := a.held[keys[1]]; first && second {
						return errBoom // two keys that both hold something
					}
				}
				return a.mem.Release(ctx, keys)
			}
		}, "Release of two keys failed"},
		"Release of two keys frees one": {func(a *adapter) {
			a.release = func(ctx context.Context, keys []string) error {
				if len(keys) == 2 && keys[0] != keys[1] {
					return a.mem.Release(ctx, keys[:1])
				}
				return a.mem.Release(ctx, keys)
			}
		}, "after releasing every key the pool is as it was"},
		"Reserve without a key is accepted": {func(a *adapter) {
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				if r.Key == "" {
					return domain.Allocation{ID: "a", Value: "a"}, nil
				}
				return a.mem.Reserve(ctx, r)
			}
		}, "Reserve with no key must be an error wrapping domain.ErrInvalidRequest"},
		"Reserve without a specification is accepted": {func(a *adapter) {
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				if r.SpecificationID == "" {
					return domain.Allocation{}, domain.ErrPoolExhausted
				}
				return a.mem.Reserve(ctx, r)
			}
		}, "Reserve with no specification must be an error wrapping domain.ErrInvalidRequest"},
		"an exhausted pool is another error": {func(a *adapter) {
			a.reserve = func(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				if r.SpecificationID == "RS_EMPTY" {
					return domain.Allocation{}, errBoom
				}
				return a.mem.Reserve(ctx, r)
			}
		}, "exhausted pool must be an error wrapping domain.ErrPoolExhausted"},
		"an unknown pool is another error": {func(a *adapter) {
			a.pool = func(ctx context.Context, s string) (domain.Pool, error) {
				if s == "RS_NONE" {
					return domain.Pool{}, errBoom
				}
				return a.mem.Pool(ctx, s)
			}
		}, "must wrap domain.ErrNotFound"},
		"Pools ignores a cancelled context": {func(a *adapter) {
			a.pools = func(context.Context) ([]domain.Pool, error) { return a.mem.Pools(context.Background()) }
		}, "Pools must fail with the context's error"},
		"Pool ignores a cancelled context": {func(a *adapter) {
			a.pool = func(_ context.Context, s string) (domain.Pool, error) { return a.mem.Pool(context.Background(), s) }
		}, "Pool must fail with the context's error"},
		"Reserve ignores a cancelled context": {func(a *adapter) {
			a.reserve = func(_ context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
				return a.mem.Reserve(context.Background(), r)
			}
		}, "Reserve must fail with the context's error"},
		"Release ignores a cancelled context": {func(a *adapter) {
			a.release = func(_ context.Context, keys []string) error { return a.mem.Release(context.Background(), keys) }
		}, "Release must fail with the context's error"},
	} {
		t.Run(name, func(t *testing.T) {
			a := &adapter{mem: newMem()}
			tc.break_(a)

			violations := inventorycontract.Check(context.Background(), a, fixture)

			require.NotEmpty(t, violations)
			assert.Contains(t, strings.Join(violations, "\n"), tc.want)
		})
	}
}

// recorder is a Reporter that keeps what Run reports.
type recorder struct{ errors []string }

func (r *recorder) Helper()        {}
func (r *recorder) Error(a ...any) { r.errors = append(r.errors, fmt.Sprint(a...)) }

func TestRun_ReportsEveryViolationToTheTest(t *testing.T) {
	a := &adapter{mem: newMem(), release: func(ctx context.Context, keys []string) error { return ctx.Err() }}
	var r recorder

	inventorycontract.Run(&r, a, fixture)

	assert.NotEmpty(t, r.errors)
}
