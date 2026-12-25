package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/adapter/publisher"
	"tmf/services/appointment/internal/adapter/repository"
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
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		usecase.WithClock(func() time.Time { return now }))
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
