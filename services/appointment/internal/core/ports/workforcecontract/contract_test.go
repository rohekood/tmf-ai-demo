package workforcecontract_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/core/ports/workforcecontract"
)

var (
	errBoom = errors.New("errBoom")
	tue10   = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sun10   = time.Date(2027, 1, 3, 10, 0, 0, 0, time.UTC)
)

type crew struct{ techs []domain.Technician }

func (c crew) ListTechnicians(context.Context) ([]domain.Technician, error) { return c.techs, nil }

func (c crew) GetTechnician(_ context.Context, id string) (*domain.Technician, error) {
	for _, t := range c.techs {
		if t.ID == id {
			return &t, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (c crew) LockTechnicianShared(ctx context.Context, id string) (*domain.Technician, error) {
	return c.GetTechnician(ctx, id)
}

func tech(id string) domain.Technician {
	return domain.Technician{ID: id, Name: id, Shifts: domain.WorkWeek(8, 16), Areas: []string{domain.AnyArea}}
}

func job(id string, start time.Time) ports.DispatchRequest {
	return ports.DispatchRequest{
		WorkOrderID: id, AppointmentID: "app-" + id, TechnicianID: "TECH-001", WorkType: domain.WorkTypeInstallation,
		Start: start, End: start.Add(2 * time.Hour), UpdatedAt: tue10.Add(-time.Hour),
	}
}

var fixture = workforcecontract.Fixture{
	Technician: "TECH-001", Unknown: "TECH-404", Dispatch: job("wo-1", tue10), Refused: job("wo-2", sun10),
}

// broken is the stand-in with one behaviour replaced, to prove the contract notices it. Every
// field that is set replaces the method of the same name.
type broken struct {
	*standin.StandIn
	technicians          func(context.Context) ([]domain.Technician, error)
	technician           func(context.Context, string) (*domain.Technician, error)
	technicianForBooking func(context.Context, string) (*domain.Technician, error)
	dispatch             func(context.Context, ports.DispatchRequest) error
	cancelDispatch       func(context.Context, string) error
}

func (b broken) Technicians(ctx context.Context) ([]domain.Technician, error) {
	if b.technicians != nil {
		return b.technicians(ctx)
	}
	return b.StandIn.Technicians(ctx)
}

func (b broken) Technician(ctx context.Context, id string) (*domain.Technician, error) {
	if b.technician != nil {
		return b.technician(ctx, id)
	}
	return b.StandIn.Technician(ctx, id)
}

func (b broken) TechnicianForBooking(ctx context.Context, id string) (*domain.Technician, error) {
	if b.technicianForBooking != nil {
		return b.technicianForBooking(ctx, id)
	}
	return b.StandIn.TechnicianForBooking(ctx, id)
}

func (b broken) Dispatch(ctx context.Context, d ports.DispatchRequest) error {
	if b.dispatch != nil {
		return b.dispatch(ctx, d)
	}
	return b.StandIn.Dispatch(ctx, d)
}

func (b broken) CancelDispatch(ctx context.Context, id string) error {
	if b.cancelDispatch != nil {
		return b.cancelDispatch(ctx, id)
	}
	return b.StandIn.CancelDispatch(ctx, id)
}

func good(techs ...domain.Technician) broken {
	if len(techs) == 0 {
		techs = []domain.Technician{tech("TECH-001"), tech("TECH-002")}
	}
	return broken{StandIn: standin.New(crew{techs: techs})}
}

func TestAConformingAdapterHasNoViolation(t *testing.T) {
	assert.Empty(t, workforcecontract.Check(context.Background(), good(), fixture))
	workforcecontract.Run(t, good(), fixture)
}

// Every rule of the contract is checked: an adapter that breaks it is reported, naming the rule.
func TestABrokenAdapterIsCaught(t *testing.T) {
	for name, tc := range map[string]struct {
		adapter func() broken
		want    string
	}{
		"Technicians fails": {func() broken {
			b := good()
			b.technicians = func(context.Context) ([]domain.Technician, error) { return nil, errBoom }
			return b
		}, "Technicians failed"},
		"no technician at all": {func() broken {
			b := good()
			b.technicians = func(context.Context) ([]domain.Technician, error) { return nil, nil }
			return b
		}, "returned no technician"},
		"an invalid technician": {func() broken {
			b := good()
			b.technicians = func(ctx context.Context) ([]domain.Technician, error) {
				all, err := b.StandIn.Technicians(ctx)
				all = slices.Clone(all)
				if len(all) > 0 {
					all[len(all)-1].ID = "bad id"
				}
				return all, err
			}
			return b
		}, "is not valid"},
		"technicians not in id order": {func() broken {
			return good(tech("TECH-002"), tech("TECH-001"))
		}, "ordered by id"},
		"a repeated id": {func() broken {
			return good(tech("TECH-001"), tech("TECH-001"))
		}, "must not repeat an id"},
		"the fixture technician is not listed": {func() broken {
			return good(tech("TECH-009"))
		}, "is not among the listed"},
		"Technician fails": {func() broken {
			b := good()
			b.technician = func(context.Context, string) (*domain.Technician, error) { return nil, errBoom }
			return b
		}, "Technician of a listed technician failed"},
		"Technician differs from the list": {func() broken {
			b := good()
			b.technician = func(ctx context.Context, id string) (*domain.Technician, error) {
				got, err := b.StandIn.Technician(ctx, id)
				if got != nil {
					got.Name = "someone else"
				}
				return got, err
			}
			return b
		}, "Technician must return what Technicians lists"},
		"Technician of an unknown id": {func() broken {
			b := good()
			b.technician = func(ctx context.Context, id string) (*domain.Technician, error) {
				if id == fixture.Unknown {
					return nil, errBoom
				}
				return b.StandIn.Technician(ctx, id)
			}
			return b
		}, "Technician of an unknown id must be domain.ErrNotFound"},
		"TechnicianForBooking differs from the list": {func() broken {
			b := good()
			b.technicianForBooking = func(ctx context.Context, id string) (*domain.Technician, error) {
				got, err := b.StandIn.TechnicianForBooking(ctx, id)
				if got != nil {
					got.Areas = []string{"elsewhere"}
				}
				return got, err
			}
			return b
		}, "TechnicianForBooking must return what Technicians lists"},
		"Dispatch of a valid work order fails": {func() broken {
			b := good()
			b.dispatch = func(context.Context, ports.DispatchRequest) error { return domain.ErrWorkforceUnavailable }
			return b
		}, "Dispatch of a valid work order failed"},
		"Dispatch is not idempotent": {func() broken {
			b := good()
			seen := false
			b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error {
				if seen && d == fixture.Dispatch {
					return domain.ErrAlreadyExists
				}
				seen = seen || d == fixture.Dispatch
				return b.StandIn.Dispatch(ctx, d)
			}
			return b
		}, "(idempotent)"},
		"a newer version is refused": {func() broken {
			b := good()
			b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error {
				if d.UpdatedAt.After(fixture.Dispatch.UpdatedAt) {
					return domain.ErrAlreadyExists
				}
				return b.StandIn.Dispatch(ctx, d)
			}
			return b
		}, "newer version"},
		"an older version is an error": {func() broken {
			b := good()
			b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error {
				if d.UpdatedAt.Before(fixture.Dispatch.UpdatedAt) {
					return domain.ErrAlreadyExists
				}
				return b.StandIn.Dispatch(ctx, d)
			}
			return b
		}, "older version"},
		"a refused slot is accepted": {func() broken {
			b := good()
			b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error {
				if d.WorkOrderID == fixture.Refused.WorkOrderID {
					return nil
				}
				return b.StandIn.Dispatch(ctx, d)
			}
			return b
		}, "cannot take the slot must be domain.ErrSlotUnavailable"},
		"an unknown technician is accepted": {func() broken {
			b := good()
			b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error {
				if d.TechnicianID == fixture.Unknown {
					return nil
				}
				return b.StandIn.Dispatch(ctx, d)
			}
			return b
		}, "unknown technician must be a validation error"},
		"a work order without an id is accepted": {func() broken {
			b := good()
			b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error {
				if d.WorkOrderID == "" {
					return nil
				}
				return b.StandIn.Dispatch(ctx, d)
			}
			return b
		}, "without a work order id"},
		"an empty slot is accepted": {func() broken {
			b := good()
			b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error {
				if d.End.Equal(d.Start) {
					return nil
				}
				return b.StandIn.Dispatch(ctx, d)
			}
			return b
		}, "empty slot"},
		"CancelDispatch of a held work order fails": {func() broken {
			b := good()
			b.cancelDispatch = func(context.Context, string) error { return errBoom }
			return b
		}, "CancelDispatch of a held work order failed"},
		"CancelDispatch is not idempotent": {func() broken {
			b := good()
			gone := map[string]bool{}
			b.cancelDispatch = func(ctx context.Context, id string) error {
				if gone[id] {
					return domain.ErrNotFound
				}
				gone[id] = true
				return b.StandIn.CancelDispatch(ctx, id)
			}
			return b
		}, "withdrawn work order must succeed"},
		"CancelDispatch of an unknown work order fails": {func() broken {
			b := good()
			b.cancelDispatch = func(ctx context.Context, id string) error {
				if id == "wo-the-provider-never-saw" {
					return domain.ErrNotFound
				}
				return b.StandIn.CancelDispatch(ctx, id)
			}
			return b
		}, "unknown work order must succeed"},
	} {
		t.Run(name, func(t *testing.T) {
			got := workforcecontract.Check(context.Background(), tc.adapter(), fixture)
			require.NotEmpty(t, got, "the contract did not notice")
			if tc.want != "" {
				assert.Contains(t, strings.Join(got, "\n"), tc.want)
			}
		})
	}
}

func TestEveryMethodMustHonourACancelledContext(t *testing.T) {
	b := good()
	ignore := context.WithoutCancel
	b.technicians = func(ctx context.Context) ([]domain.Technician, error) { return b.StandIn.Technicians(ignore(ctx)) }
	b.technician = func(ctx context.Context, id string) (*domain.Technician, error) {
		return b.StandIn.Technician(ignore(ctx), id)
	}
	b.technicianForBooking = func(ctx context.Context, id string) (*domain.Technician, error) {
		return b.StandIn.TechnicianForBooking(ignore(ctx), id)
	}
	b.dispatch = func(ctx context.Context, d ports.DispatchRequest) error { return b.StandIn.Dispatch(ignore(ctx), d) }
	b.cancelDispatch = func(ctx context.Context, id string) error { return b.StandIn.CancelDispatch(ignore(ctx), id) }
	got := strings.Join(workforcecontract.Check(context.Background(), b, fixture), "\n")
	for _, m := range []string{"Technicians", "Technician", "TechnicianForBooking", "Dispatch", "CancelDispatch"} {
		assert.Contains(t, got, m+" must fail with the context's error", m)
	}
}

// recorder is a Reporter that remembers what Run reports.
type recorder struct{ errs []any }

func (r *recorder) Helper()        {}
func (r *recorder) Error(a ...any) { r.errs = append(r.errs, a...) }

func TestRunReportsEveryViolationToTheReporter(t *testing.T) {
	b := good()
	b.cancelDispatch = func(context.Context, string) error { return errBoom }
	r := &recorder{}
	workforcecontract.Run(r, b, fixture)
	assert.NotEmpty(t, r.errs)
}
