// Package standin is the stand-in field workforce management system (WFM): a test double for the
// provider behind ports.Workforce, for tests and staging only. Its roster is the technicians,
// shifts and coverage areas kept in the service's own database (the crew an operator maintains
// through the technician admin API, or the fixture DefaultCrew seeds), and it accepts every
// dispatch it could take, remembering the jobs in memory. The contract it stands in for is
// docs/interfaces/external/wfm.md, section 11 lists what it does not do.
package standin

import (
	"context"
	"errors"
	"sync"

	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

// Crew is the roster the stand-in reads: the technician part of the service's repository.
type Crew interface {
	ListTechnicians(ctx context.Context) ([]domain.Technician, error)
	GetTechnician(ctx context.Context, id string) (*domain.Technician, error)
	// LockTechnicianShared reads a technician and holds the row until the transaction ends.
	LockTechnicianShared(ctx context.Context, id string) (*domain.Technician, error)
}

// StandIn implements ports.Workforce over a Crew.
type StandIn struct {
	crew Crew

	mu   sync.Mutex
	jobs map[string]ports.DispatchRequest
}

var _ ports.Workforce = (*StandIn)(nil)

// New returns a stand-in WFM over the crew.
func New(crew Crew) *StandIn {
	return &StandIn{crew: crew, jobs: map[string]ports.DispatchRequest{}}
}

// DefaultCrew is the fixture crew of the stand-in: two technicians working Monday to Friday
// 08:00 to 16:00 UTC (the calendar grid) in every area. It is what migrations 000001 and 000005
// used to seed; seeding it is now an explicit choice of the stand-in's operator.
func DefaultCrew() []domain.Technician {
	return []domain.Technician{
		{ID: "TECH-001", Name: "Field technician 1", Shifts: domain.WorkWeek(8, 16), Areas: []string{domain.AnyArea}},
		{ID: "TECH-002", Name: "Field technician 2", Shifts: domain.WorkWeek(8, 16), Areas: []string{domain.AnyArea}},
	}
}

// Technicians returns the crew by id.
func (s *StandIn) Technicians(ctx context.Context) ([]domain.Technician, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.crew.ListTechnicians(ctx)
}

// Technician returns one technician.
func (s *StandIn) Technician(ctx context.Context, id string) (*domain.Technician, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.crew.GetTechnician(ctx, id)
}

// TechnicianForBooking returns the technician and holds the row for the transaction.
func (s *StandIn) TechnicianForBooking(ctx context.Context, id string) (*domain.Technician, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.crew.LockTechnicianShared(ctx, id)
}

// Dispatch accepts the work order when the technician exists and can take the slot and the place,
// and remembers it, replacing an earlier version of the same work order unless that one is newer.
func (s *StandIn) Dispatch(ctx context.Context, d ports.DispatchRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.WorkOrderID == "" || d.TechnicianID == "" {
		return domain.Invalid("a work order id and a technician id are required")
	}
	if !d.End.After(d.Start) {
		return domain.Invalid("the end of the slot must be after its start")
	}
	t, err := s.crew.GetTechnician(ctx, d.TechnicianID)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Invalid("technician %q is unknown to the workforce system", d.TechnicianID)
	}
	if err != nil {
		return err
	}
	if !t.CanTake(domain.Slot{Start: d.Start, End: d.End}, d.Place) {
		return domain.ErrSlotUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.jobs[d.WorkOrderID]; ok && held.UpdatedAt.After(d.UpdatedAt) {
		return nil
	}
	s.jobs[d.WorkOrderID] = d
	return nil
}

// CancelDispatch forgets the work order; one it does not hold is fine.
func (s *StandIn) CancelDispatch(ctx context.Context, workOrderID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, workOrderID)
	return nil
}

// Dispatched returns the version of the work order the stand-in holds, for tests and diagnostics.
func (s *StandIn) Dispatched(workOrderID string) (ports.DispatchRequest, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.jobs[workOrderID]
	return d, ok
}

// Held is how many work orders the stand-in holds.
func (s *StandIn) Held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.jobs)
}
