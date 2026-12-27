// Package inventorycontract is the contract test of ports.Inventory: the behaviour
// docs/interfaces/external/network-inventory.md requires of every adapter, as a check any adapter's
// tests can run. The stand-in passes it in internal/adapter/inventory/standin, and a real OSS
// adapter must pass it too, against the system's sandbox in staging, with a fixture naming a pool
// the sandbox keeps stocked and one it keeps empty.
package inventorycontract

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/google/uuid"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
)

// Fixture names the pools the adapter under test is known to serve.
type Fixture struct {
	// Stocked is a specification whose pool has at least two free resources when the test starts.
	Stocked string
	// Exhausted is a specification whose pool exists and has no free resource. Empty skips the
	// exhaustion rule, for a sandbox that cannot keep a pool empty.
	Exhausted string
	// Unknown is a specification the inventory has no pool for. Empty skips the rule.
	Unknown string
}

// Check runs the contract against inv and returns every violation, none when inv conforms. It
// leaves every reservation it made released, whatever it found. It makes its own keys (UUIDs), so
// a rerun against a sandbox needs no fresh fixture.
func Check(ctx context.Context, inv ports.Inventory, f Fixture) []string {
	var v []string
	add := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }
	var keys []string
	newKey := func() string {
		k := uuid.NewString()
		keys = append(keys, k)
		return k
	}
	defer func() { _ = inv.Release(context.WithoutCancel(ctx), keys) }()
	req := func(key string) domain.ReserveRequest {
		return domain.ReserveRequest{Key: key, SpecificationID: f.Stocked, Reference: "contract-test"}
	}
	pool := func() (domain.Pool, bool) {
		p, err := inv.Pool(ctx, f.Stocked)
		if err != nil {
			add("Pool of the stocked specification %s failed: %v", f.Stocked, err)
			return p, false
		}
		return p, true
	}

	before, ok := pool()
	if !ok {
		return v
	}
	switch {
	case before.SpecificationID != f.Stocked:
		add("Pool must answer with the pool of the specification asked for, got %q", before.SpecificationID)
	case before.Total < 0 || before.Allocated < 0 || before.Allocated > before.Total:
		add("a pool counts 0 <= Allocated <= Total, got Allocated %d of Total %d", before.Allocated, before.Total)
	case before.Available() < 2:
		add("the fixture's stocked pool needs 2 free resources, it has %d", before.Available())
		return v
	}

	pools, err := inv.Pools(ctx)
	switch {
	case err != nil:
		add("Pools failed: %v", err)
	default:
		if !containsPool(pools, before) {
			add("Pools must list the pool that Pool reads: %+v not in %+v", before, pools)
		}
	}

	k1 := newKey()
	first, err := inv.Reserve(ctx, req(k1))
	switch {
	case err != nil:
		add("Reserve in a stocked pool failed: %v", err)
	case first.ID == "" || first.Value == "":
		add("a reservation needs the resource's id and value, got %+v", first)
	}
	if after, ok := pool(); ok && after.Allocated != before.Allocated+1 {
		add("a reservation takes one resource: Allocated was %d, is %d", before.Allocated, after.Allocated)
	}

	if again, err := inv.Reserve(ctx, req(k1)); err != nil || !reflect.DeepEqual(again, first) {
		add("the same key must give the first reservation: %+v then %+v, %v", first, again, err)
	}
	if after, ok := pool(); ok && after.Allocated != before.Allocated+1 {
		add("a repeated key takes nothing more: Allocated is %d, want %d", after.Allocated, before.Allocated+1)
	}

	k2 := newKey()
	second, err := inv.Reserve(ctx, req(k2))
	switch {
	case err != nil:
		add("Reserve of a second key failed: %v", err)
	case second.ID == first.ID || second.Value == first.Value:
		add("two keys must hold two resources: %+v and %+v", first, second)
	}

	if err := inv.Release(ctx, []string{k1}); err != nil {
		add("Release failed: %v", err)
	}
	if after, ok := pool(); ok && after.Allocated != before.Allocated+1 {
		add("Release gives the key's resource back: Allocated is %d, want %d (the second key still holds one)", after.Allocated, before.Allocated+1)
	}
	for i := 1; i <= 2; i++ {
		if err := inv.Release(ctx, []string{k1, uuid.NewString()}); err != nil {
			add("Release must be idempotent and ignore a key that holds nothing, call %d failed: %v", i, err)
		}
	}
	if after, ok := pool(); ok && after.Allocated != before.Allocated+1 {
		add("Release of a released key frees nothing more: Allocated is %d, want %d", after.Allocated, before.Allocated+1)
	}
	if err := inv.Release(ctx, nil); err != nil {
		add("Release of no key must not fail: %v", err)
	}

	k3 := newKey()
	if _, err := inv.Reserve(ctx, req(k3)); err != nil {
		add("a released resource must be reservable again: %v", err)
	}
	if err := inv.Release(ctx, []string{k2, k3}); err != nil {
		add("Release of two keys failed: %v", err)
	}
	if end, ok := pool(); ok && end.Allocated != before.Allocated {
		add("after releasing every key the pool is as it was: Allocated is %d, was %d", end.Allocated, before.Allocated)
	}

	for name, bad := range map[string]domain.ReserveRequest{
		"no key":           {SpecificationID: f.Stocked},
		"no specification": {Key: uuid.NewString()},
	} {
		if _, err := inv.Reserve(ctx, bad); !errors.Is(err, domain.ErrInvalidRequest) {
			add("Reserve with %s must be an error wrapping domain.ErrInvalidRequest, got %v", name, err)
		}
	}

	if f.Exhausted != "" {
		k := newKey()
		_, err := inv.Reserve(ctx, domain.ReserveRequest{Key: k, SpecificationID: f.Exhausted})
		if !errors.Is(err, domain.ErrPoolExhausted) {
			add("Reserve in an exhausted pool must be an error wrapping domain.ErrPoolExhausted, got %v", err)
		}
	}
	if f.Unknown != "" {
		if _, err := inv.Pool(ctx, f.Unknown); !errors.Is(err, domain.ErrNotFound) {
			add("Pool of a specification the inventory has no pool for must wrap domain.ErrNotFound, got %v", err)
		}
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := inv.Pools(cancelled); !errors.Is(err, context.Canceled) {
		add("Pools must fail with the context's error when the context is cancelled, got %v", err)
	}
	if _, err := inv.Pool(cancelled, f.Stocked); !errors.Is(err, context.Canceled) {
		add("Pool must fail with the context's error when the context is cancelled, got %v", err)
	}
	if _, err := inv.Reserve(cancelled, req(uuid.NewString())); !errors.Is(err, context.Canceled) {
		add("Reserve must fail with the context's error when the context is cancelled, got %v", err)
	}
	if err := inv.Release(cancelled, []string{k2}); !errors.Is(err, context.Canceled) {
		add("Release must fail with the context's error when the context is cancelled, got %v", err)
	}
	return v
}

func containsPool(pools []domain.Pool, p domain.Pool) bool {
	for _, q := range pools {
		if q.SpecificationID == p.SpecificationID {
			return q.Total == p.Total && q.Allocated == p.Allocated
		}
	}
	return false
}

// Reporter is the part of *testing.T Run needs.
type Reporter interface {
	Helper()
	Error(args ...any)
}

// Run reports every violation Check finds to t, which a *testing.T fails on.
func Run(t Reporter, inv ports.Inventory, f Fixture) {
	t.Helper()
	for _, msg := range Check(context.Background(), inv, f) {
		t.Error(msg)
	}
}
