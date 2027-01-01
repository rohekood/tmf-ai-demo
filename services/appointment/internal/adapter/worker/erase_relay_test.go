package worker_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/appointment/internal/adapter/publisher"
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/adapter/worker"
	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

// relayingCanceller runs the outbox relay (a real worker batch) after each erase-driven cancel: the
// window between phase 1 and the erase transaction, in which a row left PENDING would be published.
type relayingCanceller struct {
	inner ports.AppointmentCanceller
	relay func()
}

func (c relayingCanceller) CancelForErasure(ctx context.Context, id string) (*domain.Appointment, error) {
	a, err := c.inner.CancelForErasure(ctx, id)
	c.relay()
	return a, err
}

// The relay runs after every cancel of phase 1 and again after the erase: nothing it publishes names
// the customer, and no row that names the customer is left for it (PERSONAL_DATA.md 3.6). It does
// relay the anonymised evt.appointment.cancelled and evt.workorder.cancelled of each visit (TMF646
// AppointmentStateChangeEvent, TMF697): ids, technician, slot and new state only. Mutation checks:
// wiring the plain Scheduling.Cancel (both cancel events with the customer and order) fails the
// customer assertions; wiring CancelForErasure to record nothing removes the cancel events from the
// relayed keys (the scrub exclusion is covered in the repository package).
func TestEraseCustomer_TheRelayNeverPublishesTheCancelEventsOfTheErasedCustomer(t *testing.T) {
	db := newDB(t)
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		standin.New(repository.NewRepo(db)), usecase.WithClock(func() time.Time { return now }), usecase.WithLocalCrew())
	ctx := context.Background()
	repo := repository.NewRepo(db)
	for _, tech := range standin.DefaultCrew() {
		require.NoError(t, repository.NewTransactionManager(db).Run(ctx, func(ctx context.Context) error { return repo.CreateTechnician(ctx, &tech) }))
	}
	const customer, order = "0a1b2c3d-0000-4000-8000-abcdef012345", "ord-erase-"
	var ids []string
	for i := 0; i < 2; i++ {
		a, _, err := uc.Book(ctx, ports.BookingRequest{Start: at.Add(time.Duration(i) * 2 * time.Hour), End: at.Add(time.Duration(i+1) * 2 * time.Hour),
			CustomerID: customer, OrderID: fmt.Sprintf("%s%d", order, i), PlaceID: "place-1"})
		require.NoError(t, err)
		ids = append(ids, a.ID)
	}
	// The booking events are not the subject: let the relay publish them first.
	pub := &fakePub{}
	relay := worker.NewOutboxWorker(db, pub, "ex.domain.workforce")
	relay.ProcessBatch(ctx)
	booked := pub.count()
	require.Equal(t, 4, booked)

	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	require.NoError(t, err)
	eraser := usecase.NewEraseCustomer(repository.NewErasureRepo(db, keys, 7*24*time.Hour), repository.NewTransactionManager(db),
		relayingCanceller{inner: uc, relay: func() {
			var pending []repository.OutboxEventModel
			require.NoError(t, db.Where("status = ?", repository.StatusPending).Find(&pending).Error)
			for _, r := range pending {
				assert.NotContains(t, string(r.Payload), customer, "a PENDING row naming the customer is publishable: %s", r.RoutingKey)
				assert.NotContains(t, string(r.Payload), order, r.RoutingKey)
			}
			relay.ProcessBatch(ctx)
		}}, keys, func() time.Time { return now })

	require.NoError(t, eraser.EraseCustomer(ctx, customer))
	relay.ProcessBatch(ctx)

	for _, c := range pub.calls[booked:] {
		assert.NotContains(t, c.Body, customer, c.Key)
		assert.NotContains(t, c.Body, order, c.Key)
	}
	assert.ElementsMatch(t, []string{
		"evt.appointment.cancelled", "evt.workorder.cancelled", "evt.appointment.cancelled", "evt.workorder.cancelled", erasure.ConfirmationRoutingKey,
	}, keysOf(pub.calls[booked:]), "the anonymised cancel events of both visits, then the confirmation")
	cancelled := 0
	for _, c := range pub.calls[booked:] {
		if c.Key == erasure.ConfirmationRoutingKey {
			continue
		}
		cancelled++
		assert.Contains(t, c.Body, `"anonymised":true`, c.Key)
		assert.Contains(t, c.Body, `"cancelled"`, c.Key)
	}
	assert.Equal(t, 4, cancelled)
	for _, id := range ids {
		var status string
		require.NoError(t, db.Raw("SELECT status FROM appointments WHERE id = ?", id).Scan(&status).Error)
		assert.Equal(t, domain.AppointmentCancelled, status)
	}
	var leftover int64
	require.NoError(t, db.Raw("SELECT count(*) FROM outbox_events WHERE status = 'PENDING' AND payload::text LIKE ?", "%"+strings.ToLower(customer)+"%").Scan(&leftover).Error)
	assert.Zero(t, leftover)
}

func keysOf(calls []published) []string {
	var out []string
	for _, c := range calls {
		out = append(out, c.Key)
	}
	return out
}
