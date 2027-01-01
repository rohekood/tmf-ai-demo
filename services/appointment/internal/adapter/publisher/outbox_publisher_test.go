package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/adapter/publisher"
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

var (
	now = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	tue = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
)

type flow struct {
	db *gorm.DB
	uc *usecase.Scheduling
}

func newFlow(t *testing.T) flow {
	t.Helper()
	db := newDB(t)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), standin.New(repository.NewRepo(db)),
		usecase.WithClock(func() time.Time { return now }), usecase.WithLocalCrew())
	return flow{db: db, uc: uc}
}

func (f flow) outbox(t *testing.T) []repository.OutboxEventModel {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Order("created_at, id").Find(&rows).Error)
	return rows
}

// userCtx is a request context as the HTTP middleware builds it.
func userCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
}

func TestBookAndComplete_EachWritesItsOutboxRowsWithTheUserAndCorrelation(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()

	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), CustomerID: "cust-1", OrderID: "ord-1", PlaceID: "place-1"})
	require.NoError(t, err)
	rows := f.outbox(t)
	require.Len(t, rows, 2)
	assert.Equal(t, domain.EvtAppointmentBooked, rows[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"appointment":{"id":"`+a.ID+`","status":"confirmed","technicianId":"TECH-001",
		"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z","customerId":"cust-1",
		"productOrderId":"ord-1","placeId":"place-1","workOrderId":"`+w.ID+`"}}`, string(rows[0].Payload))
	assert.Equal(t, domain.EvtWorkOrderCreated, rows[1].RoutingKey)
	assert.JSONEq(t, `{"workOrder":{"id":"`+w.ID+`","state":"acknowledged","type":"installation","appointmentId":"`+a.ID+`",
		"technicianId":"TECH-001","scheduledStartDateTime":"2026-12-29T10:00:00Z","scheduledEndDateTime":"2026-12-29T12:00:00Z",
		"productOrderId":"ord-1"}}`, string(rows[1].Payload))

	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.ErrorIs(t, err, domain.ErrInvalidTransition, "an unstarted work order cannot complete")
	require.Len(t, f.outbox(t), 2, "a refused completion records no event")

	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	require.ErrorIs(t, err, domain.ErrInvalidTransition, "a visit cannot start before its slot")
	require.Len(t, f.outbox(t), 2)
	slotStarted(t)
	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	require.NoError(t, err)
	require.Len(t, f.outbox(t), 2, "starting the job records no event")

	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	rows = f.outbox(t)
	require.Len(t, rows, 3)
	assert.Equal(t, domain.EvtWorkOrderCompleted, rows[2].RoutingKey)
	var done struct {
		WorkOrder struct {
			State          string
			CompletionDate time.Time `json:"completionDate"`
			AppointmentID  string    `json:"appointmentId"`
		} `json:"workOrder"`
	}
	require.NoError(t, json.Unmarshal(rows[2].Payload, &done))
	assert.Equal(t, domain.WorkCompleted, done.WorkOrder.State)
	assert.Equal(t, now, done.WorkOrder.CompletionDate)
	assert.Equal(t, a.ID, done.WorkOrder.AppointmentID)

	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	assert.Len(t, f.outbox(t), 3, "completing twice records one event")
}

func TestEvents_StoreNoHeadersForAContextWithoutIdentity(t *testing.T) {
	f := newFlow(t)
	_, _, err := f.uc.Book(context.Background(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	rows := f.outbox(t)
	require.Len(t, rows, 2)
	assert.JSONEq(t, `{}`, string(rows[0].Headers))
}

func TestFailedBooking_LeavesNoRowAndNoOutboxEvent(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	req := ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"}
	_, _, err := f.uc.Book(ctx, req)
	require.NoError(t, err)

	_, _, err = f.uc.Book(ctx, req)
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
	assert.Len(t, f.outbox(t), 2, "only the first booking left events")
	var n int64
	require.NoError(t, f.db.Table("work_orders").Count(&n).Error)
	assert.EqualValues(t, 1, n)
}

// The state change and its event commit or roll back together.
func TestStateAndEvent_RollBackTogether(t *testing.T) {
	f := newFlow(t)
	tm := repository.NewTransactionManager(f.db)
	repo := repository.NewRepo(f.db)
	pub := publisher.NewOutboxPublisher()
	boom := errors.New("boom")
	a := &domain.Appointment{ID: "11111111-1111-1111-1111-111111111111", TechnicianID: "TECH-001", Start: tue, End: tue.Add(2 * time.Hour), Status: domain.AppointmentConfirmed, CreatedAt: now, UpdatedAt: now}
	w := &domain.WorkOrder{ID: "22222222-2222-2222-2222-222222222222", AppointmentID: a.ID, TechnicianID: "TECH-001", WorkType: domain.WorkTypeInstallation, State: domain.WorkAcknowledged, ScheduledStart: tue, ScheduledEnd: tue.Add(2 * time.Hour), CreatedAt: now, UpdatedAt: now}

	err := tm.Run(context.Background(), func(ctx context.Context) error {
		if err := repo.CreateAppointment(ctx, a, w); err != nil {
			return err
		}
		if err := pub.PublishAppointmentBooked(ctx, *a); err != nil {
			return err
		}
		return boom
	})
	require.ErrorIs(t, err, boom)
	assert.Empty(t, f.outbox(t), "the event rolled back with the booking")
	var n int64
	require.NoError(t, f.db.Table("appointments").Count(&n).Error)
	assert.Zero(t, n, "the booking rolled back with the event")

	// The other way round: the event cannot be written, so the booking is rolled back too.
	require.NoError(t, f.db.Exec("ALTER TABLE outbox_events RENAME COLUMN payload TO payload_gone").Error)
	_, _, err = f.uc.Book(context.Background(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.Error(t, err)
	require.NoError(t, f.db.Table("appointments").Count(&n).Error)
	assert.Zero(t, n)
}

func TestPublish_OutsideATransactionIsRefused(t *testing.T) {
	pub := publisher.NewOutboxPublisher()
	ctx := context.Background()

	assert.ErrorIs(t, pub.PublishAppointmentBooked(ctx, domain.Appointment{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, pub.PublishWorkOrderCreated(ctx, domain.WorkOrder{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, pub.PublishWorkOrderCompleted(ctx, domain.WorkOrder{}), repository.ErrNoTransaction)
}

func TestOutboxEvents_IsNotAudited(t *testing.T) {
	f := newFlow(t)
	_, _, err := f.uc.Book(userCtx(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.NoError(t, err)

	var triggers, audited int64
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM information_schema.triggers WHERE event_object_table = 'outbox_events'`).Scan(&triggers).Error)
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'outbox_events'`).Scan(&audited).Error)
	assert.Zero(t, triggers)
	assert.Zero(t, audited)
}

// Concurrent bookings of one slot through the whole stack: two technicians, so exactly two of the
// requests win (one technician each) and the rest are refused; no technician is booked twice.
func TestConcurrentBookings_NeverDoubleBookATechnician(t *testing.T) {
	f := newFlow(t)
	const racers = 8
	type result struct {
		tech string
		err  error
	}
	results := make(chan result, racers)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		go func() {
			<-start
			a, _, err := f.uc.Book(userCtx(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
			r := result{err: err}
			if a != nil {
				r.tech = a.TechnicianID
			}
			results <- r
		}()
	}
	close(start)
	booked := map[string]int{}
	refused := 0
	for i := 0; i < racers; i++ {
		r := <-results
		switch {
		case r.err == nil:
			booked[r.tech]++
		case errors.Is(r.err, domain.ErrSlotUnavailable):
			refused++
		default:
			t.Errorf("unexpected error: %v", r.err)
		}
	}
	assert.Equal(t, map[string]int{"TECH-001": 1, "TECH-002": 1}, booked)
	assert.Equal(t, racers-2, refused)
	assert.Len(t, f.outbox(t), 4, "two bookings, two events each")
}

// Two completions of one work order at once: one completes it, the other sees it completed, and
// exactly one completion event is recorded.
func TestConcurrentCompletions_RecordOneEvent(t *testing.T) {
	f := newFlow(t)
	_, w, err := f.uc.Book(userCtx(), ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	slotStarted(t)
	_, err = f.uc.ChangeWorkOrderState(userCtx(), w.ID, domain.WorkInProgress)
	require.NoError(t, err)

	errs := make(chan error, 4)
	start := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			<-start
			_, err := f.uc.ChangeWorkOrderState(userCtx(), w.ID, domain.WorkCompleted)
			errs <- err
		}()
	}
	close(start)
	for i := 0; i < 4; i++ {
		require.NoError(t, <-errs)
	}
	var n int64
	require.NoError(t, f.db.Model(&repository.OutboxEventModel{}).Where("routing_key = ?", domain.EvtWorkOrderCompleted).Count(&n).Error)
	assert.EqualValues(t, 1, n)
}

var wed = tue.Add(24 * time.Hour)

func TestCancel_FreesTheSlotAndRecordsEachEventOnce(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	slot := ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001", OrderID: "ord-1"}
	a, w, err := f.uc.Book(ctx, slot)
	require.NoError(t, err)

	got, err := f.uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.AppointmentCancelled, got.Status)
	rows := f.outbox(t)
	require.Len(t, rows, 4)
	assert.Equal(t, domain.EvtAppointmentCancelled, rows[2].RoutingKey)
	assert.JSONEq(t, `{"appointment":{"id":"`+a.ID+`","status":"cancelled","technicianId":"TECH-001",
		"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z","productOrderId":"ord-1","workOrderId":"`+w.ID+`"}}`,
		string(rows[2].Payload))
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[2].Headers))
	assert.Equal(t, domain.EvtWorkOrderCancelled, rows[3].RoutingKey)
	assert.Contains(t, string(rows[3].Payload), `"state": "cancelled"`) // jsonb normalises the spacing

	_, err = f.uc.Cancel(ctx, a.ID)
	require.NoError(t, err)
	assert.Len(t, f.outbox(t), 4, "cancelling twice records no second event")

	again, _, err := f.uc.Book(ctx, slot)
	require.NoError(t, err, "the cancelled slot is bookable again")
	assert.NotEqual(t, a.ID, again.ID)
	free, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: tue, To: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, free, 1)
	assert.Equal(t, 1, free[0].Free, "only the new booking holds TECH-001")
}

func TestReschedule_MovesTheSlotAndTheWorkOrderAndRecordsEachEventOnce(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)

	got, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, wed, got.Start)
	assert.Equal(t, w.ID, got.WorkOrderID)
	moved, err := f.uc.GetWorkOrder(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, wed, moved.ScheduledStart)

	rows := f.outbox(t)
	require.Len(t, rows, 4)
	assert.Equal(t, domain.EvtAppointmentRescheduled, rows[2].RoutingKey)
	assert.JSONEq(t, `{"appointment":{"id":"`+a.ID+`","status":"confirmed","technicianId":"TECH-001",
		"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z","workOrderId":"`+w.ID+`"},
		"previous":{"technicianId":"TECH-001","startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z"}}`,
		string(rows[2].Payload))
	assert.Equal(t, domain.EvtWorkOrderRescheduled, rows[3].RoutingKey)
	assert.Contains(t, string(rows[3].Payload), `"scheduledStartDateTime": "2026-12-30T10:00:00Z"`)

	free, err := f.uc.SearchTimeSlots(ctx, ports.SearchRequest{From: tue, To: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, free, 1)
	assert.Equal(t, 2, free[0].Free, "the old slot is free again")
}

func TestRefusedCancelAndReschedule_RecordNothing(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	slotStarted(t)
	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	require.NoError(t, err)

	_, err = f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour)})
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted)
	require.NoError(t, err)
	_, err = f.uc.Cancel(ctx, a.ID)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Len(t, f.outbox(t), 3, "booked, created, completed: nothing for the refused calls")
}

// A reschedule and a booking racing for the same slot of the only technician allowed: exactly one
// wins, the loser is a 409 and no technician holds the slot twice. Repeated so the interleavings vary.
func TestConcurrentRescheduleAndBooking_OfOneSlotAdmitExactlyOne(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := newFlow(t)
		ctx := userCtx()
		// TECH-002 is busy in the contested slot, so the contested resource is TECH-001's.
		_, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: wed, End: wed.Add(2 * time.Hour), TechnicianID: "TECH-002"})
		require.NoError(t, err)
		a, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
		require.NoError(t, err)

		errs := make(chan error, 2)
		start := make(chan struct{})
		go func() {
			<-start
			_, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour), TechnicianID: "TECH-001"})
			errs <- err
		}()
		go func() {
			<-start
			_, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: wed, End: wed.Add(2 * time.Hour), TechnicianID: "TECH-001"})
			errs <- err
		}()
		close(start)
		var wins, refused int
		for i := 0; i < 2; i++ {
			switch err := <-errs; {
			case err == nil:
				wins++
			case errors.Is(err, domain.ErrSlotUnavailable):
				refused++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}
		assert.Equal(t, 1, wins, "round %d", round)
		assert.Equal(t, 1, refused, "round %d", round)
		var n int64
		require.NoError(t, f.db.Table("appointments").Where("technician_id = ? AND slot_start = ? AND status <> ?",
			"TECH-001", wed, domain.AppointmentCancelled).Count(&n).Error)
		assert.EqualValues(t, 1, n, "round %d: TECH-001 holds the slot once", round)
	}
}

// Cancel racing completion of one appointment: they serialise on the work order lock, exactly one
// wins, and the events recorded are those of the winner only.
func TestConcurrentCancelAndCompletion_ExactlyOneWins(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour)})
	require.NoError(t, err)
	slotStarted(t)
	_, err = f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkInProgress)
	require.NoError(t, err)

	errs := make(chan error, 2)
	start := make(chan struct{})
	go func() { <-start; _, err := f.uc.Cancel(ctx, a.ID); errs <- err }()
	go func() { <-start; _, err := f.uc.ChangeWorkOrderState(ctx, w.ID, domain.WorkCompleted); errs <- err }()
	close(start)
	var failed int
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			failed++
			assert.ErrorIs(t, err, domain.ErrInvalidTransition)
		}
	}
	assert.Equal(t, 1, failed)
	var terminal int64
	require.NoError(t, f.db.Model(&repository.OutboxEventModel{}).
		Where("routing_key IN ?", []string{domain.EvtWorkOrderCancelled, domain.EvtWorkOrderCompleted}).Count(&terminal).Error)
	assert.EqualValues(t, 1, terminal)
}

// finalState is the appointment and its work order as stored, read straight from the tables.
type finalState struct {
	ApptTech, ApptStatus string
	ApptStart            time.Time
	WOTech, WOState      string
	WOStart              time.Time
}

func (f flow) finalState(t *testing.T, apptID string) finalState {
	t.Helper()
	var s finalState
	require.NoError(t, f.db.Raw(`SELECT a.technician_id AS appt_tech, a.status AS appt_status, a.slot_start AS appt_start,
		w.technician_id AS wo_tech, w.state AS wo_state, w.scheduled_start AS wo_start
		FROM appointments a JOIN work_orders w ON w.appointment_id = a.id WHERE a.id = ?`, apptID).Scan(&s).Error)
	s.ApptStart, s.WOStart = s.ApptStart.UTC(), s.WOStart.UTC()
	return s
}

func (f flow) count(t *testing.T, routingKey string) int {
	t.Helper()
	var n int64
	require.NoError(t, f.db.Model(&repository.OutboxEventModel{}).Where("routing_key = ?", routingKey).Count(&n).Error)
	return int(n)
}

// assertSlotHeldOnce checks the partial unique index held: no (technician, slot) has two live rows.
func (f flow) assertSlotHeldOnce(t *testing.T, msg string) {
	t.Helper()
	var dup int64
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM (SELECT 1 FROM appointments WHERE status <> 'cancelled'
		GROUP BY technician_id, slot_start HAVING count(*) > 1) d`).Scan(&dup).Error)
	assert.Zero(t, dup, msg)
}

type movePayload struct {
	Appointment struct {
		Start time.Time `json:"startDateTime"`
	} `json:"appointment"`
	Previous struct {
		Start time.Time `json:"startDateTime"`
	} `json:"previous"`
}

// lockGate holds the first reschedule attempt open, inside its transaction right after it locked the
// work order, until release is closed. It makes a race deterministic: whatever starts meanwhile
// either waits on the lock (as it must) or visibly gets past it.
type lockGate struct {
	calls   atomic.Int32
	entered chan int32
	release chan struct{}
	once    sync.Once
}

func newLockGate() *lockGate {
	return &lockGate{entered: make(chan int32, 16), release: make(chan struct{})}
}

func (g *lockGate) hook(_ context.Context, _ string) {
	n := g.calls.Add(1)
	g.entered <- n
	if n == 1 {
		<-g.release
	}
}

func (g *lockGate) open() { g.once.Do(func() { close(g.release) }) }

// newGatedFlow is newFlow with the gate's hook installed.
func newGatedFlow(t *testing.T) (flow, *lockGate) {
	t.Helper()
	g := newLockGate()
	db := newDB(t)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), standin.New(repository.NewRepo(db)),
		usecase.WithClock(func() time.Time { return now }), usecase.WithLocalCrew(), usecase.WithAfterLockHook(g.hook))
	return flow{db: db, uc: uc}, g
}

// A reschedule holding the work order lock, a cancel arriving meanwhile: the cancel waits, then
// applies to the moved appointment. Deterministic: the reschedule is held open until the cancel has
// been watched not to get through. The appointment and work order agree, each event is recorded
// once. The opposite order (the cancel first) is refused with no trace.
func TestConcurrentRescheduleAndCancel_OfOneAppointmentEndConsistent(t *testing.T) {
	f, g := newGatedFlow(t)
	ctx := userCtx()
	a, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	require.Len(t, f.outbox(t), 2)

	rescheduleErr, cancelErr := raceBlocked(t, f, g,
		func() error {
			_, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour)})
			return err
		},
		func() error { _, err := f.uc.Cancel(ctx, a.ID); return err },
	)
	require.NoError(t, rescheduleErr)
	require.NoError(t, cancelErr)

	s := f.finalState(t, a.ID)
	assert.Equal(t, domain.AppointmentCancelled, s.ApptStatus)
	assert.Equal(t, domain.WorkCancelled, s.WOState)
	assert.Equal(t, s.ApptTech, s.WOTech, "technician agrees")
	assert.Equal(t, s.ApptStart, s.WOStart, "slot agrees")
	assert.Equal(t, wed, s.ApptStart, "the applied move is what was cancelled")
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentRescheduled))
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderRescheduled))
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentCancelled))
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderCancelled))
	f.assertSlotHeldOnce(t, "partial unique index")

	// The cancel first: the reschedule is refused and records nothing.
	f2, g2 := newGatedFlow(t)
	g2.open()
	a2, _, err := f2.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)
	_, err = f2.uc.Cancel(ctx, a2.ID)
	require.NoError(t, err)
	_, err = f2.uc.Reschedule(ctx, a2.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour)})
	assert.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Equal(t, tue, f2.finalState(t, a2.ID).ApptStart, "the refused move left the slot")
	assert.Zero(t, f2.count(t, domain.EvtAppointmentRescheduled))
	assert.Zero(t, f2.count(t, domain.EvtWorkOrderRescheduled))
	assert.Zero(t, g2.calls.Load(), "refused up front: no transaction reached the lock")
}

// Two reschedules of one appointment to different free slots both apply, one after the other (last
// writer wins, by design): the second waits for the first's lock, so the events form one chain, the
// final state is the later move, and nothing is held twice.
func TestConcurrentReschedules_ToDifferentSlotsApplySeriallyAndAgree(t *testing.T) {
	thu := tue.Add(48 * time.Hour)
	f, g := newGatedFlow(t)
	ctx := userCtx()
	a, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)

	err1, err2 := raceBlocked(t, f, g,
		func() error {
			_, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour)})
			return err
		},
		func() error {
			_, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: thu, End: thu.Add(2 * time.Hour)})
			return err
		},
	)
	require.NoError(t, err1)
	require.NoError(t, err2)

	s := f.finalState(t, a.ID)
	assert.Equal(t, domain.AppointmentConfirmed, s.ApptStatus)
	assert.Equal(t, domain.WorkAcknowledged, s.WOState)
	assert.Equal(t, s.ApptTech, s.WOTech)
	assert.Equal(t, thu, s.ApptStart, "the second move is the last writer")
	assert.Equal(t, s.ApptStart, s.WOStart, "appointment and work order agree")
	assert.Equal(t, 2, f.count(t, domain.EvtAppointmentRescheduled), "one per applied move")
	assert.Equal(t, 2, f.count(t, domain.EvtWorkOrderRescheduled))

	// The two moves chain: tue -> wed, then wed -> thu.
	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Where("routing_key = ?", domain.EvtAppointmentRescheduled).Find(&rows).Error)
	require.Len(t, rows, 2)
	moves := map[time.Time]time.Time{} // previous start -> new start
	for _, r := range rows {
		var p movePayload
		require.NoError(t, json.Unmarshal(r.Payload, &p))
		moves[p.Previous.Start.UTC()] = p.Appointment.Start.UTC()
	}
	assert.Equal(t, map[time.Time]time.Time{tue: wed, wed: thu}, moves, "the events chain")
	f.assertSlotHeldOnce(t, "partial unique index")
}

// Two reschedules of one appointment to the same slot: the first moves it, the second waits for its
// lock, then finds the appointment already there and is a no-op, so exactly one event set is
// recorded and the slot is held once.
func TestConcurrentReschedules_ToTheSameSlotApplyOnce(t *testing.T) {
	f, g := newGatedFlow(t)
	ctx := userCtx()
	a, _, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), TechnicianID: "TECH-001"})
	require.NoError(t, err)

	move := func() error {
		_, err := f.uc.Reschedule(ctx, a.ID, ports.RescheduleRequest{Start: wed, End: wed.Add(2 * time.Hour)})
		return err
	}
	err1, err2 := raceBlocked(t, f, g, move, move)
	require.NoError(t, err1)
	require.NoError(t, err2)

	s := f.finalState(t, a.ID)
	assert.Equal(t, wed, s.ApptStart)
	assert.Equal(t, wed, s.WOStart)
	assert.Equal(t, "TECH-001", s.ApptTech)
	assert.Equal(t, s.ApptTech, s.WOTech)
	assert.Equal(t, 1, f.count(t, domain.EvtAppointmentRescheduled), "the second call emits nothing")
	assert.Equal(t, 1, f.count(t, domain.EvtWorkOrderRescheduled))
	f.assertSlotHeldOnce(t, "partial unique index")
}

// The cancel events of a visit cancelled for an erase are exactly the ids, the technician, the slot and
// the new state, marked anonymised: no customer, order or place anywhere in the row, whatever the
// booking carried. Mutation checks: publishing the ordinary events from CancelForErasure adds customerId,
// productOrderId and placeId; dropping the anonymised flag fails the JSON comparison (the scrub would
// then redact the row).
func TestCancelForErasure_WritesAnonymisedCancelEvents(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()
	a, w, err := f.uc.Book(ctx, ports.BookingRequest{Start: tue, End: tue.Add(2 * time.Hour), CustomerID: "cust-1", OrderID: "ord-1", PlaceID: "place-1"})
	require.NoError(t, err)

	_, err = f.uc.CancelForErasure(ctx, a.ID)
	require.NoError(t, err)

	rows := f.outbox(t)
	require.Len(t, rows, 4)
	assert.Equal(t, domain.EvtAppointmentCancelled, rows[2].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[2].Status)
	assert.JSONEq(t, `{"appointment":{"id":"`+a.ID+`","status":"cancelled","technicianId":"TECH-001",
		"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z","workOrderId":"`+w.ID+`"},"anonymised":true}`, string(rows[2].Payload))
	assert.Equal(t, domain.EvtWorkOrderCancelled, rows[3].RoutingKey)
	assert.JSONEq(t, `{"workOrder":{"id":"`+w.ID+`","state":"cancelled","type":"installation","appointmentId":"`+a.ID+`",
		"technicianId":"TECH-001","scheduledStartDateTime":"2026-12-29T10:00:00Z","scheduledEndDateTime":"2026-12-29T12:00:00Z"},"anonymised":true}`, string(rows[3].Payload))
	for _, r := range rows[2:] {
		for _, personal := range []string{"cust-1", "ord-1", "place-1"} {
			assert.NotContains(t, string(r.Payload), personal)
		}
	}
}
