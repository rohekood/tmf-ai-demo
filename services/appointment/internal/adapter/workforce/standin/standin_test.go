package standin_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/core/ports/workforcecontract"
)

var errBoom = errors.New("errBoom")

// crew is an in-memory roster that can fail on demand.
type crew struct {
	techs []domain.Technician
	err   error
	locks []string
}

func (c *crew) ListTechnicians(context.Context) ([]domain.Technician, error) { return c.techs, c.err }

func (c *crew) GetTechnician(_ context.Context, id string) (*domain.Technician, error) {
	if c.err != nil {
		return nil, c.err
	}
	for _, t := range c.techs {
		if t.ID == id {
			return &t, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (c *crew) LockTechnicianShared(ctx context.Context, id string) (*domain.Technician, error) {
	c.locks = append(c.locks, id)
	return c.GetTechnician(ctx, id)
}

var (
	tue10 = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	sun10 = time.Date(2027, 1, 3, 10, 0, 0, 0, time.UTC)
)

func roster() *crew {
	return &crew{techs: []domain.Technician{
		{ID: "TECH-001", Name: "One", Shifts: domain.WorkWeek(8, 16), Areas: []string{domain.AnyArea}},
		{ID: "TECH-002", Name: "Two", Shifts: domain.WorkWeek(8, 16), Areas: []string{"berlin"}},
	}}
}

func job(id, tech string, start time.Time, place domain.Place) ports.DispatchRequest {
	return ports.DispatchRequest{
		WorkOrderID: id, AppointmentID: "app-" + id, TechnicianID: tech, WorkType: domain.WorkTypeInstallation,
		Start: start, End: start.Add(2 * time.Hour), CustomerID: "c-1", OrderID: "o-1", PlaceID: "p-1", Place: place,
		UpdatedAt: tue10.Add(-24 * time.Hour),
	}
}

// Fixture is the fixture the contract test runs against the stand-in over roster.
func Fixture() workforcecontract.Fixture {
	return workforcecontract.Fixture{
		Technician: "TECH-001", Unknown: "TECH-404",
		Dispatch: job("wo-1", "TECH-001", tue10, domain.Place{}),
		Refused:  job("wo-2", "TECH-001", sun10, domain.Place{}),
	}
}

func TestStandInPassesTheWorkforceContract(t *testing.T) {
	workforcecontract.Run(t, standin.New(roster()), Fixture())
}

func TestDefaultCrewIsValidAndWorksTheCalendarGrid(t *testing.T) {
	got := standin.DefaultCrew()
	require.Len(t, got, 2)
	for _, tech := range got {
		_, err := tech.Validated()
		require.NoError(t, err)
		assert.True(t, tech.CanTake(domain.Slot{Start: tue10, End: tue10.Add(2 * time.Hour)}, domain.Place{}))
		assert.False(t, tech.CanTake(domain.Slot{Start: sun10, End: sun10.Add(2 * time.Hour)}, domain.Place{}))
	}
	assert.Equal(t, []string{"TECH-001", "TECH-002"}, []string{got[0].ID, got[1].ID})
}

func TestRosterReadsAndTheBookingReadHoldsTheRow(t *testing.T) {
	c := roster()
	s := standin.New(c)
	ctx := context.Background()

	all, err := s.Technicians(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 2)
	one, err := s.Technician(ctx, "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, "Two", one.Name)
	assert.Empty(t, c.locks, "a plain read takes no lock")
	held, err := s.TechnicianForBooking(ctx, "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, "Two", held.Name)
	assert.Equal(t, []string{"TECH-002"}, c.locks)

	c.err = errBoom
	_, err = s.Technicians(ctx)
	assert.ErrorIs(t, err, errBoom)
	_, err = s.Technician(ctx, "TECH-002")
	assert.ErrorIs(t, err, errBoom)
	_, err = s.TechnicianForBooking(ctx, "TECH-002")
	assert.ErrorIs(t, err, errBoom)
}

func TestDispatch(t *testing.T) {
	ctx := context.Background()
	berlin := domain.Place{City: "berlin"}

	t.Run("a technician who can take the slot and the place is accepted, and the job is held", func(t *testing.T) {
		s := standin.New(roster())
		require.NoError(t, s.Dispatch(ctx, job("wo-1", "TECH-002", tue10, berlin)))
		got, ok := s.Dispatched("wo-1")
		require.True(t, ok)
		assert.Equal(t, "TECH-002", got.TechnicianID)
		assert.Equal(t, 1, s.Held())
	})
	t.Run("a place the technician does not cover is refused as an unavailable slot", func(t *testing.T) {
		s := standin.New(roster())
		err := s.Dispatch(ctx, job("wo-1", "TECH-002", tue10, domain.Place{City: "tallinn"}))
		assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
		assert.Zero(t, s.Held())
	})
	t.Run("a newer version replaces, an older one is ignored", func(t *testing.T) {
		s := standin.New(roster())
		first := job("wo-1", "TECH-001", tue10, domain.Place{})
		require.NoError(t, s.Dispatch(ctx, first))

		moved := job("wo-1", "TECH-002", tue10.Add(2*time.Hour), berlin)
		moved.UpdatedAt = first.UpdatedAt.Add(time.Hour)
		require.NoError(t, s.Dispatch(ctx, moved))
		got, _ := s.Dispatched("wo-1")
		assert.Equal(t, "TECH-002", got.TechnicianID)

		require.NoError(t, s.Dispatch(ctx, first), "a late older version is not an error")
		got, _ = s.Dispatched("wo-1")
		assert.Equal(t, "TECH-002", got.TechnicianID, "and does not roll the job back")
		assert.Equal(t, 1, s.Held())
	})
	t.Run("invalid input is a validation error", func(t *testing.T) {
		s := standin.New(roster())
		for name, d := range map[string]ports.DispatchRequest{
			"no work order id": job("", "TECH-001", tue10, domain.Place{}),
			"no technician id": job("wo-1", "", tue10, domain.Place{}),
			"unknown":          job("wo-1", "TECH-404", tue10, domain.Place{}),
			"empty slot": func() ports.DispatchRequest {
				d := job("wo-1", "TECH-001", tue10, domain.Place{})
				d.End = d.Start
				return d
			}(),
		} {
			assert.True(t, domain.IsValidation(s.Dispatch(ctx, d)), name)
		}
		assert.Zero(t, s.Held())
	})
	t.Run("a roster failure is returned", func(t *testing.T) {
		c := roster()
		c.err = errBoom
		assert.ErrorIs(t, standin.New(c).Dispatch(ctx, job("wo-1", "TECH-001", tue10, domain.Place{})), errBoom)
	})
}

func TestCancelDispatch(t *testing.T) {
	ctx := context.Background()
	s := standin.New(roster())
	require.NoError(t, s.Dispatch(ctx, job("wo-1", "TECH-001", tue10, domain.Place{})))
	require.NoError(t, s.CancelDispatch(ctx, "wo-1"))
	_, ok := s.Dispatched("wo-1")
	assert.False(t, ok)
	assert.NoError(t, s.CancelDispatch(ctx, "wo-1"), "withdrawing twice is fine")
}
