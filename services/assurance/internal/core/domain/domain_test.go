package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/core/domain"
)

var now = time.Date(2026, 12, 28, 9, 0, 0, 123456789, time.FixedZone("x", 7200))

func TestCanTransition_IsTheStatusMachine(t *testing.T) {
	allowed := map[[2]string]bool{
		{domain.StatusAcknowledged, domain.StatusInProgress}: true,
		{domain.StatusAcknowledged, domain.StatusResolved}:   true,
		{domain.StatusAcknowledged, domain.StatusCancelled}:  true,
		{domain.StatusInProgress, domain.StatusResolved}:     true,
		{domain.StatusInProgress, domain.StatusCancelled}:    true,
		{domain.StatusResolved, domain.StatusClosed}:         true,
	}
	all := []string{domain.StatusAcknowledged, domain.StatusInProgress, domain.StatusResolved, domain.StatusClosed, domain.StatusCancelled}
	for _, from := range all {
		for _, to := range all {
			assert.Equal(t, allowed[[2]string{from, to}], domain.CanTransition(from, to), "%s -> %s", from, to)
		}
	}
}

func TestNewTicket_IsAcknowledgedWithADatabaseExactClock(t *testing.T) {
	r := domain.TicketRequest{Name: "n", Severity: domain.SeverityMajor, TicketType: "t", Source: domain.SourceManual, OrderID: "o"}

	tk := domain.NewTicket(r, now)

	assert.True(t, domain.IsCanonicalUUID(tk.ID))
	assert.Equal(t, domain.StatusAcknowledged, tk.Status)
	assert.Equal(t, time.Date(2026, 12, 28, 7, 0, 0, 123456000, time.UTC), tk.CreatedAt)
	assert.Equal(t, tk.CreatedAt, tk.UpdatedAt)
	assert.Equal(t, "o", tk.OrderID)
	assert.Nil(t, tk.ResolvedAt)
}

func TestTicketRequest_Validate(t *testing.T) {
	ok := domain.TicketRequest{Name: "n", Severity: domain.SeverityMinor, TicketType: "t"}
	require.NoError(t, ok.Validate())

	for name, mutate := range map[string]func(*domain.TicketRequest){
		"no name":            func(r *domain.TicketRequest) { r.Name = " " },
		"long name":          func(r *domain.TicketRequest) { r.Name = strings.Repeat("é", 257) },
		"long description":   func(r *domain.TicketRequest) { r.Description = strings.Repeat("x", 2001) },
		"unknown severity":   func(r *domain.TicketRequest) { r.Severity = "blocker" },
		"no type":            func(r *domain.TicketRequest) { r.TicketType = "" },
		"long type":          func(r *domain.TicketRequest) { r.TicketType = strings.Repeat("x", 65) },
		"long order id":      func(r *domain.TicketRequest) { r.OrderID = strings.Repeat("x", 129) },
		"long service order": func(r *domain.TicketRequest) { r.ServiceOrderID = strings.Repeat("x", 129) },
		"long saga":          func(r *domain.TicketRequest) { r.SagaID = strings.Repeat("x", 129) },
		"long customer":      func(r *domain.TicketRequest) { r.CustomerID = strings.Repeat("x", 129) },
	} {
		r := ok
		mutate(&r)
		assert.ErrorIs(t, r.Validate(), domain.ErrInvalidRequest, name)
	}
	for _, s := range []string{domain.SeverityMinor, domain.SeverityMajor, domain.SeverityCritical} {
		r := ok
		r.Severity = s
		assert.NoError(t, r.Validate(), s)
	}
	// The bounds themselves are fine.
	r := ok
	r.Name, r.Description, r.TicketType, r.OrderID = strings.Repeat("n", 256), strings.Repeat("d", 2000), strings.Repeat("t", 64), strings.Repeat("o", 128)
	assert.NoError(t, r.Validate())
}

func TestFailedServiceOrder_Request(t *testing.T) {
	r, err := domain.FailedServiceOrder{ID: "so-1", ExternalID: "po-1", SagaID: "s", CustomerID: "c", Reason: "no capacity"}.Request()

	require.NoError(t, err)
	assert.Equal(t, domain.TicketRequest{
		Name: "Fulfilment fallout: service order so-1 failed", Description: "Service order so-1 of product order po-1 failed: no capacity",
		Severity: "major", TicketType: "fulfilmentFallout", Source: "serviceOrderFailed", SourceKey: "serviceOrder:so-1",
		OrderID: "po-1", ServiceOrderID: "so-1", SagaID: "s", CustomerID: "c",
	}, r)

	r, err = domain.FailedServiceOrder{ID: "so-1", ExternalID: "po-1", OrderID: "po-9"}.Request()
	require.NoError(t, err)
	assert.Equal(t, "po-9", r.OrderID, "the event's orderId wins over the externalId")

	for _, id := range []string{"", strings.Repeat("x", 129)} {
		_, err = domain.FailedServiceOrder{ID: id}.Request()
		assert.ErrorIs(t, err, domain.ErrInvalidRequest, "id of %d characters", len(id))
	}
	_, err = domain.FailedServiceOrder{ID: "so-1", Reason: strings.Repeat("x", 3000)}.Request()
	assert.NoError(t, err, "a long reason is cut, not refused")
	r, _ = domain.FailedServiceOrder{ID: "so-1", Reason: strings.Repeat("é", 3000)}.Request()
	assert.Len(t, []rune(r.Description), 2000)
}

func TestHeldOrder_Request(t *testing.T) {
	r, err := domain.HeldOrder{OrderID: "o-1", SagaID: "s", CustomerID: "c", Reasons: []string{"A", "B"}}.Request()

	require.NoError(t, err)
	assert.Equal(t, domain.TicketRequest{
		Name: "Credit review: order o-1 is held", Description: "Order o-1 is held for the credit review: A, B",
		Severity: "minor", TicketType: "creditReview", Source: "orderHeld", SourceKey: "order:o-1:held",
		OrderID: "o-1", SagaID: "s", CustomerID: "c",
	}, r)

	r, err = domain.HeldOrder{OrderID: "o-1"}.Request()
	require.NoError(t, err)
	assert.Contains(t, r.Description, "no reason given")

	for _, id := range []string{"", strings.Repeat("x", 129)} {
		_, err = domain.HeldOrder{OrderID: id}.Request()
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	}
	r, err = domain.HeldOrder{OrderID: "o-1", Reasons: []string{strings.Repeat("é", 3000)}}.Request()
	require.NoError(t, err)
	assert.Len(t, []rune(r.Description), 2000)
}

func TestCompensationAlert_Request(t *testing.T) {
	a := domain.CompensationAlert{ID: "comp-1", Exception: "deactivationUnanswered", Message: "no result", ServiceOrderID: "so-1", ServiceOrderItemID: "i-1", ActivationExternalID: "act-1"}
	r, err := a.Request()

	require.NoError(t, err)
	assert.Equal(t, domain.TicketRequest{
		Name:           "Configuration left on the network: service order so-1 item i-1",
		Description:    "The compensating deactivation comp-1 of activation act-1 (service order so-1, item i-1) ended as deactivationUnanswered: no result",
		Severity:       "major",
		TicketType:     "compensationFailed",
		Source:         "compensationAlert",
		SourceKey:      "compensation:comp-1",
		ServiceOrderID: "so-1",
	}, r)

	for _, bad := range []domain.CompensationAlert{
		{ServiceOrderID: "so-1"}, {ID: "c"}, {ID: strings.Repeat("x", 129), ServiceOrderID: "so-1"}, {ID: "c", ServiceOrderID: strings.Repeat("x", 129)},
	} {
		_, err = bad.Request()
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	}
	a.Message = strings.Repeat("é", 3000)
	r, err = a.Request()
	require.NoError(t, err)
	assert.Len(t, []rune(r.Description), 2000)
}

func TestTicket_Transition(t *testing.T) {
	tk := domain.NewTicket(domain.TicketRequest{Name: "n", Severity: "minor", TicketType: "t"}, now)
	later := now.Add(time.Hour)

	changed, err := tk.Transition(domain.StatusInProgress, domain.TransitionRequest{Reason: "on it"}, later)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "on it", tk.StatusChangeReason)
	assert.Nil(t, tk.ResolvedAt)

	changed, err = tk.Transition(domain.StatusInProgress, domain.TransitionRequest{Reason: "again"}, later.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, changed, "the status it is in already")
	assert.Equal(t, "on it", tk.StatusChangeReason, "nothing changed")

	changed, err = tk.Transition(domain.StatusResolved, domain.TransitionRequest{Reason: "done", Resolution: "fixed", ResolutionCode: "retry"}, later)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "fixed", tk.Resolution)
	assert.Equal(t, "retry", tk.ResolutionCode)
	require.NotNil(t, tk.ResolvedAt)
	assert.Equal(t, tk.UpdatedAt, *tk.ResolvedAt)

	_, err = tk.Transition(domain.StatusInProgress, domain.TransitionRequest{}, later)
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "a resolved ticket is never reopened")
	assert.Equal(t, domain.StatusResolved, tk.Status)

	_, err = tk.Transition(domain.StatusClosed, domain.TransitionRequest{}, later)
	require.NoError(t, err)
	assert.Equal(t, "fixed", tk.Resolution, "closing keeps the resolution")
}

func TestTransitionRequest_Validate(t *testing.T) {
	id := "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	for _, to := range []string{"inProgress", "closed", "cancelled"} {
		assert.NoError(t, domain.TransitionRequest{ID: id, To: to}.Validate(), to)
	}
	assert.NoError(t, domain.TransitionRequest{ID: id, To: "resolved", Resolution: "fixed", ResolutionCode: strings.Repeat("c", 64)}.Validate())

	for name, r := range map[string]domain.TransitionRequest{
		"bad id":            {ID: "nope", To: "closed"},
		"acknowledged":      {ID: id, To: "acknowledged"},
		"unknown":           {ID: id, To: "held"},
		"no status":         {ID: id},
		"resolved, no text": {ID: id, To: "resolved"},
		"resolved, blank":   {ID: id, To: "resolved", Resolution: "  "},
		"long reason":       {ID: id, To: "closed", Reason: strings.Repeat("x", 257)},
		"long resolution":   {ID: id, To: "resolved", Resolution: strings.Repeat("x", 2001)},
		"long code":         {ID: id, To: "resolved", Resolution: "x", ResolutionCode: strings.Repeat("c", 65)},
	} {
		assert.ErrorIs(t, r.Validate(), domain.ErrInvalidRequest, name)
	}
}

func TestIsCanonicalUUID(t *testing.T) {
	assert.True(t, domain.IsCanonicalUUID("7c9e6679-7425-40de-944b-e07fc1f90ae7"))
	for _, s := range []string{"", "nope", "7C9E6679-7425-40DE-944B-E07FC1F90AE7", "7c9e6679742540de944be07fc1f90ae7", "{7c9e6679-7425-40de-944b-e07fc1f90ae7}"} {
		assert.False(t, domain.IsCanonicalUUID(s), s)
	}
}

func TestTicket_Transition_CreditReviewNeedsAReviewDecision(t *testing.T) {
	held := func() domain.Ticket {
		return domain.NewTicket(domain.TicketRequest{Name: "n", Severity: "minor", TicketType: "creditReview", Source: domain.SourceOrderHeld, OrderID: "o"}, now)
	}
	for _, code := range []string{"", "Approved", "approve", " approved", "retry", "REJECTED"} {
		tk := held()
		changed, err := tk.Transition(domain.StatusResolved, domain.TransitionRequest{Resolution: "x", ResolutionCode: code}, now)
		require.ErrorIs(t, err, domain.ErrInvalidRequest, "code %q", code)
		assert.Contains(t, err.Error(), "approved")
		assert.Contains(t, err.Error(), "rejected")
		assert.False(t, changed)
		assert.Equal(t, domain.StatusAcknowledged, tk.Status, "the ticket is unchanged")
		assert.Nil(t, tk.ResolvedAt)
	}
	for _, code := range []string{domain.ResolutionApproved, domain.ResolutionRejected} {
		tk := held()
		changed, err := tk.Transition(domain.StatusResolved, domain.TransitionRequest{Resolution: "x", ResolutionCode: code}, now)
		require.NoError(t, err)
		assert.True(t, changed)
		assert.Equal(t, code, tk.ResolutionCode)
	}

	// Only a resolution of a credit review is constrained: other moves and other tickets are free.
	tk := held()
	_, err := tk.Transition(domain.StatusInProgress, domain.TransitionRequest{}, now)
	require.NoError(t, err)
	_, err = tk.Transition(domain.StatusCancelled, domain.TransitionRequest{}, now)
	assert.NoError(t, err)
	manual := domain.NewTicket(domain.TicketRequest{Name: "n", Severity: "minor", TicketType: "t", Source: domain.SourceManual}, now)
	_, err = manual.Transition(domain.StatusResolved, domain.TransitionRequest{Resolution: "x", ResolutionCode: "retry"}, now)
	assert.NoError(t, err)
}
