package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

func appointmentEvent() domain.AppointmentEvent {
	return domain.AppointmentEvent{
		AppointmentID: uuid.NewString(), CustomerID: "cust-1",
		Start: time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 11, 0, 0, 0, time.UTC),
	}
}

func TestAppointmentBooked_SendsOneNotificationPerAppointmentWhateverTheDeliveries(t *testing.T) {
	s, repo, ch := setup()
	e := appointmentEvent()
	for i := 0; i < 3; i++ {
		require.NoError(t, s.AppointmentBooked(context.Background(), e), "delivery %d", i+1)
	}

	require.Len(t, ch.sent, 1)
	m := ch.sent[0]
	assert.Equal(t, domain.TypeAppointmentBooked, m.Type)
	assert.Equal(t, "cust-1", m.CustomerID)
	assert.Equal(t, e.AppointmentID, m.AppointmentID)
	assert.Empty(t, m.OrderID)
	assert.Empty(t, m.BillID)
	assert.Equal(t, "Appointment booked", m.Subject)
	assert.Contains(t, m.Content, e.AppointmentID)
	assert.Contains(t, m.Content, "2027-01-05T09:00:00Z")
	assert.Contains(t, m.Content, "2027-01-05T11:00:00Z")
	require.Len(t, repo.messages, 1)
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
}

func TestAppointmentBooked_TheSlotIsInUTCWhateverZoneTheEventWasParsedIn(t *testing.T) {
	s, _, ch := setup()
	e := appointmentEvent()
	zone := time.FixedZone("x", 3600)
	e.Start, e.End = e.Start.In(zone), e.End.In(zone)
	require.NoError(t, s.AppointmentBooked(context.Background(), e))
	assert.Contains(t, ch.sent[0].Content, "2027-01-05T09:00:00Z")
}

func TestAppointmentBooked_EachAppointmentOfTheSameOrderIsNotifiedAndCompletionIsItsOwnMessage(t *testing.T) {
	s, _, ch := setup()
	order := uuid.NewString()
	first, second := appointmentEvent(), appointmentEvent()
	first.OrderID, second.OrderID = order, order

	require.NoError(t, s.AppointmentBooked(context.Background(), first))
	require.NoError(t, s.AppointmentBooked(context.Background(), second))
	require.NoError(t, s.AppointmentCompleted(context.Background(), domain.AppointmentEvent{AppointmentID: first.AppointmentID}))
	require.NoError(t, s.AppointmentCompleted(context.Background(), domain.AppointmentEvent{AppointmentID: first.AppointmentID}))

	require.Len(t, ch.sent, 3, "a rebooked visit is told again; a repeated completion is not")
	assert.Equal(t, domain.TypeAppointmentCompleted, ch.sent[2].Type)
	assert.Equal(t, first.AppointmentID, ch.sent[2].AppointmentID)
	assert.Equal(t, "cust-1", ch.sent[2].CustomerID, "the customer is that of the booking message")
	assert.Equal(t, "Appointment completed", ch.sent[2].Subject)
	assert.Contains(t, ch.sent[2].Content, first.AppointmentID)
}

func TestAppointmentBooked_ResolvesTheCustomerFromTheOrdersEarlierMessage(t *testing.T) {
	s, repo, ch := setup()
	order := stored(repo, domain.StateCompleted, 0)
	e := appointmentEvent()
	e.CustomerID, e.OrderID = "", order.OrderID

	require.NoError(t, s.AppointmentBooked(context.Background(), e))

	require.Len(t, ch.sent, 1)
	assert.Equal(t, "cust-1", ch.sent[0].CustomerID)
}

func TestAppointmentCompleted_ResolvesTheCustomerFromTheOrderWhenNoBookingWasSeen(t *testing.T) {
	s, repo, ch := setup()
	order := stored(repo, domain.StateCompleted, 0)

	require.NoError(t, s.AppointmentCompleted(context.Background(), domain.AppointmentEvent{AppointmentID: uuid.NewString(), OrderID: order.OrderID}))

	require.Len(t, ch.sent, 1)
	assert.Equal(t, "cust-1", ch.sent[0].CustomerID)
}

func TestAppointmentBooked_TrimsTheCustomerId(t *testing.T) {
	s, _, ch := setup()
	e := appointmentEvent()
	e.CustomerID = "  cust-1 "
	require.NoError(t, s.AppointmentBooked(context.Background(), e))
	assert.Equal(t, "cust-1", ch.sent[0].CustomerID)
}

func TestAppointmentEvents_WithoutAFindableCustomerAreLoggedAndDropped(t *testing.T) {
	logs := captureLog(t)
	s, repo, ch := setup()
	e := appointmentEvent()
	e.CustomerID = ""

	require.NoError(t, s.AppointmentBooked(context.Background(), e), "booked by hand, nobody to tell")
	e.OrderID = uuid.NewString()
	require.NoError(t, s.AppointmentBooked(context.Background(), e), "an order this service never saw")
	e.OrderID = "WO-by-hand"
	require.NoError(t, s.AppointmentCompleted(context.Background(), e), "a reference that is no order id is not looked up")

	assert.Empty(t, ch.sent)
	assert.Empty(t, repo.messages)
	assert.Contains(t, logs.String(), "without a customer")
	assert.Contains(t, logs.String(), e.AppointmentID)
}

func TestAppointmentEvents_WithoutAnAppointmentAreAcknowledgedAndLogged(t *testing.T) {
	logs := captureLog(t)
	s, repo, ch := setup()

	require.NoError(t, s.AppointmentCompleted(context.Background(), domain.AppointmentEvent{OrderID: uuid.NewString()}))

	assert.Empty(t, ch.sent)
	assert.Empty(t, repo.messages)
	assert.Contains(t, logs.String(), "without an appointment id")
}

func TestAppointmentEvents_RefuseWhatCanNeverBeProcessedAndWriteNothing(t *testing.T) {
	s, repo, ch := setup()
	bad := appointmentEvent()
	bad.AppointmentID = "nope"
	assert.ErrorIs(t, s.AppointmentBooked(context.Background(), bad), domain.ErrInvalidEvent)
	assert.ErrorIs(t, s.AppointmentCompleted(context.Background(), bad), domain.ErrInvalidEvent)

	noSlot := appointmentEvent()
	noSlot.End = noSlot.Start
	assert.ErrorIs(t, s.AppointmentBooked(context.Background(), noSlot), domain.ErrInvalidEvent)
	noSlot.Start, noSlot.End = time.Time{}, time.Time{}
	assert.ErrorIs(t, s.AppointmentBooked(context.Background(), noSlot), domain.ErrInvalidEvent)
	assert.NoError(t, s.AppointmentCompleted(context.Background(), domain.AppointmentEvent{AppointmentID: noSlot.AppointmentID, CustomerID: "c"}),
		"a completion needs no slot")

	long := appointmentEvent()
	long.CustomerID = string(make([]byte, 129))
	assert.ErrorIs(t, s.AppointmentBooked(context.Background(), long), domain.ErrInvalidEvent)

	require.Len(t, ch.sent, 1, "only the completion without a slot was sent")
	assert.Len(t, repo.messages, 1)
}

func TestAppointmentEvents_StorageFailuresAreReturnedForRedelivery(t *testing.T) {
	s, repo, _ := setup()
	e := appointmentEvent()
	repo.createErr = errors.New("db")
	assert.EqualError(t, s.AppointmentBooked(context.Background(), e), "db")

	repo.createErr = nil
	e.CustomerID = ""
	repo.appointmentLookupErr = errors.New("appointment lookup down")
	assert.EqualError(t, s.AppointmentBooked(context.Background(), e), "appointment lookup down")

	repo.appointmentLookupErr = nil
	repo.lookupErr = errors.New("order lookup down")
	e.OrderID = uuid.NewString()
	assert.EqualError(t, s.AppointmentBooked(context.Background(), e), "order lookup down")
}

func TestAppointmentBooked_GivesUpAtTheCeilingAndLogsTheAppointmentNotTheOrder(t *testing.T) {
	s, repo, ch := setup()
	logs := captureLog(t)
	e := appointmentEvent()
	ch.err = errors.New("channel down")
	for i := 1; i < domain.MaxSendAttempts; i++ {
		require.Error(t, s.AppointmentBooked(context.Background(), e))
	}
	require.NoError(t, s.AppointmentBooked(context.Background(), e))

	assert.Equal(t, domain.StateFailed, repo.messages[0].State)
	assert.Contains(t, logs.String(), `"appointmentId"`)
	assert.NotContains(t, logs.String(), `"orderId"`)
}
