// Package workforcecontract is the contract test of ports.Workforce: the behaviour
// docs/interfaces/external/wfm.md requires of every adapter, as a check any adapter's tests can
// run. The stand-in passes it in internal/adapter/workforce/standin, and a real provider's adapter
// must pass it too, against the provider's sandbox in staging, with a fixture the sandbox knows.
package workforcecontract

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

// Fixture names what the provider under test is known to hold and to refuse.
type Fixture struct {
	// Technician is the id of a technician the provider offers.
	Technician string
	// Unknown is an id the provider has no technician for.
	Unknown string
	// Dispatch is a valid work order for Technician, in a slot and place the technician can take.
	Dispatch ports.DispatchRequest
	// Refused is a valid work order whose technician cannot take its slot (the provider answers
	// domain.ErrSlotUnavailable).
	Refused ports.DispatchRequest
}

// Check runs the contract against w and returns every violation, none when w conforms.
func Check(ctx context.Context, w ports.Workforce, f Fixture) []string {
	var v []string
	add := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }

	listed, err := w.Technicians(ctx)
	if err != nil {
		add("Technicians failed: %v", err)
	}
	if len(listed) == 0 {
		add("Technicians returned no technician: the fixture needs at least one")
	}
	ids := make([]string, 0, len(listed))
	var known *domain.Technician
	for i, t := range listed {
		ids = append(ids, t.ID)
		if _, err := t.Validated(); err != nil {
			add("technician %q is not valid: %v", t.ID, err)
		}
		if t.ID == f.Technician {
			known = &listed[i]
		}
	}
	if !slices.IsSorted(ids) {
		add("Technicians must be ordered by id, got %v", ids)
	}
	if len(slices.Compact(slices.Clone(ids))) != len(ids) {
		add("Technicians must not repeat an id, got %v", ids)
	}
	if known == nil {
		add("the fixture technician %q is not among the listed ones %v", f.Technician, ids)
	}

	for name, get := range map[string]func(context.Context, string) (*domain.Technician, error){
		"Technician": w.Technician, "TechnicianForBooking": w.TechnicianForBooking,
	} {
		got, err := get(ctx, f.Technician)
		switch {
		case err != nil:
			add("%s of a listed technician failed: %v", name, err)
		case known != nil && !reflect.DeepEqual(*got, *known):
			add("%s must return what Technicians lists: %+v, then %+v", name, *known, *got)
		}
		if _, err := get(ctx, f.Unknown); !errors.Is(err, domain.ErrNotFound) {
			add("%s of an unknown id must be domain.ErrNotFound, got %v", name, err)
		}
	}

	if err := w.Dispatch(ctx, f.Dispatch); err != nil {
		add("Dispatch of a valid work order failed: %v", err)
	}
	if err := w.Dispatch(ctx, f.Dispatch); err != nil {
		add("Dispatch of the same work order again must succeed (idempotent), got %v", err)
	}
	newer := f.Dispatch
	newer.UpdatedAt = newer.UpdatedAt.Add(1)
	if err := w.Dispatch(ctx, newer); err != nil {
		add("Dispatch of a newer version of the same work order must replace it, got %v", err)
	}
	older := f.Dispatch
	older.UpdatedAt = older.UpdatedAt.Add(-1)
	if err := w.Dispatch(ctx, older); err != nil {
		add("Dispatch of an older version must be accepted and ignored, not an error, got %v", err)
	}
	if err := w.Dispatch(ctx, f.Refused); !errors.Is(err, domain.ErrSlotUnavailable) {
		add("Dispatch to a technician who cannot take the slot must be domain.ErrSlotUnavailable, got %v", err)
	}
	unknown := f.Dispatch
	unknown.TechnicianID = f.Unknown
	if err := w.Dispatch(ctx, unknown); !domain.IsValidation(err) {
		add("Dispatch to an unknown technician must be a validation error, got %v", err)
	}
	empty := f.Dispatch
	empty.WorkOrderID = ""
	if err := w.Dispatch(ctx, empty); !domain.IsValidation(err) {
		add("Dispatch without a work order id must be a validation error, got %v", err)
	}
	backwards := f.Dispatch
	backwards.End = backwards.Start
	if err := w.Dispatch(ctx, backwards); !domain.IsValidation(err) {
		add("Dispatch of an empty slot must be a validation error, got %v", err)
	}

	if err := w.CancelDispatch(ctx, f.Dispatch.WorkOrderID); err != nil {
		add("CancelDispatch of a held work order failed: %v", err)
	}
	if err := w.CancelDispatch(ctx, f.Dispatch.WorkOrderID); err != nil {
		add("CancelDispatch of a withdrawn work order must succeed (idempotent), got %v", err)
	}
	if err := w.CancelDispatch(ctx, "wo-the-provider-never-saw"); err != nil {
		add("CancelDispatch of an unknown work order must succeed (idempotent), got %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	calls := map[string]error{}
	_, calls["Technicians"] = w.Technicians(cancelled)
	_, calls["Technician"] = w.Technician(cancelled, f.Technician)
	_, calls["TechnicianForBooking"] = w.TechnicianForBooking(cancelled, f.Technician)
	calls["Dispatch"] = w.Dispatch(cancelled, f.Dispatch)
	calls["CancelDispatch"] = w.CancelDispatch(cancelled, f.Dispatch.WorkOrderID)
	for _, name := range []string{"Technicians", "Technician", "TechnicianForBooking", "Dispatch", "CancelDispatch"} {
		if !errors.Is(calls[name], context.Canceled) {
			add("%s must fail with the context's error when the context is cancelled, got %v", name, calls[name])
		}
	}
	return v
}

// Reporter is the part of *testing.T Run needs.
type Reporter interface {
	Helper()
	Error(args ...any)
}

// Run reports every violation Check finds to t, which a *testing.T fails on.
func Run(t Reporter, w ports.Workforce, f Fixture) {
	t.Helper()
	for _, msg := range Check(context.Background(), w, f) {
		t.Error(msg)
	}
}
