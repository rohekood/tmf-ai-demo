package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
)

type fakeRepo struct {
	created   []domain.ProductOrder
	events    []domain.OutboxEvent
	createErr error
	orders    []domain.ProductOrder
	getErr    error
	listErr   error
	filter    domain.OrderFilter
	gotID     string

	cancelErr    error
	cancelledIDs []string
	cancelledAt  []time.Time
	result       string
	cancelOrder  domain.ProductOrder
	answers      []domain.OutboxEvent

	completeErr    error
	completeResult string
	completedIDs   []string
	completedAt    []time.Time
	completed      []domain.OutboxEvent
	completeOrder  domain.ProductOrder

	reviewErr    error
	reviewOrder  domain.ProductOrder
	reviewResult string
	reviewedIDs  []string
	reviewedBy   []string
	reviewedAt   []time.Time
	reviewEvents []domain.OutboxEvent

	fulfilErr    error
	fulfilResult string
	fulfilOrder  domain.ProductOrder
	fulfilPrev   string
	fulfilCmds   []domain.FulfilmentCommand
	fulfilAt     []time.Time
	fulfilEvents []domain.OutboxEvent

	installErr    error
	installResult string
	installState  string
	installOrder  domain.ProductOrder
	installCmds   []domain.InstallationCommand
	installAt     []time.Time
	installEvents []domain.OutboxEvent

	requestErr    error
	requestResult string
	requestOrder  domain.ProductOrder
	requestedIDs  []string
	requestedAt   []time.Time
	requestEvents []domain.OutboxEvent

	terminateErr    error
	terminated      []domain.ProductOrder
	terminatedItems [][]domain.OwnedProduct
	terminateEvents []domain.OutboxEvent
}

func (f *fakeRepo) CreateTermination(_ context.Context, o domain.ProductOrder, products []domain.OwnedProduct, created func(domain.ProductOrder) domain.OutboxEvent) error {
	if f.terminateErr != nil {
		return f.terminateErr
	}
	f.terminated = append(f.terminated, o)
	f.terminatedItems = append(f.terminatedItems, products)
	f.terminateEvents = append(f.terminateEvents, created(o))
	return nil
}

func (f *fakeRepo) RequestCancel(_ context.Context, id string, at time.Time, answer func(domain.ProductOrder, string) domain.OutboxEvent) (string, error) {
	if f.requestErr != nil {
		return "", f.requestErr
	}
	f.requestedIDs = append(f.requestedIDs, id)
	f.requestedAt = append(f.requestedAt, at)
	f.requestEvents = append(f.requestEvents, answer(f.requestOrder, f.requestResult))
	return f.requestResult, nil
}

func (f *fakeRepo) RecordInstallation(_ context.Context, cmd domain.InstallationCommand, at time.Time, installed func(domain.ProductOrder) domain.OutboxEvent) (string, string, error) {
	if f.installErr != nil {
		return "", "", f.installErr
	}
	f.installCmds = append(f.installCmds, cmd)
	f.installAt = append(f.installAt, at)
	if f.installResult == domain.InstallationApplied {
		f.installEvents = append(f.installEvents, installed(f.installOrder))
	}
	return f.installResult, f.installState, nil
}

func (f *fakeRepo) RecordFulfilment(_ context.Context, cmd domain.FulfilmentCommand, at time.Time, changed func(domain.ProductOrder, string) domain.OutboxEvent) (string, error) {
	if f.fulfilErr != nil {
		return "", f.fulfilErr
	}
	f.fulfilCmds = append(f.fulfilCmds, cmd)
	f.fulfilAt = append(f.fulfilAt, at)
	if f.fulfilResult == domain.FulfilmentApplied {
		f.fulfilEvents = append(f.fulfilEvents, changed(f.fulfilOrder, f.fulfilPrev))
	}
	return f.fulfilResult, nil
}

func (f *fakeRepo) ReviewOrder(_ context.Context, id, decision string, at time.Time, answer func(domain.ProductOrder, string) domain.OutboxEvent) error {
	if f.reviewErr != nil {
		return f.reviewErr
	}
	f.reviewedIDs = append(f.reviewedIDs, id)
	f.reviewedBy = append(f.reviewedBy, decision)
	f.reviewedAt = append(f.reviewedAt, at)
	f.reviewEvents = append(f.reviewEvents, answer(f.reviewOrder, f.reviewResult))
	return nil
}

func (f *fakeRepo) CompleteOrder(_ context.Context, id string, at time.Time, completed func(domain.ProductOrder) domain.OutboxEvent) (string, error) {
	if f.completeErr != nil {
		return "", f.completeErr
	}
	f.completedIDs = append(f.completedIDs, id)
	f.completedAt = append(f.completedAt, at)
	f.completed = append(f.completed, completed(f.completeOrder))
	return f.completeResult, nil
}

func (f *fakeRepo) CancelOrder(_ context.Context, id string, at time.Time, answer func(domain.ProductOrder, string) domain.OutboxEvent) error {
	if f.cancelErr != nil {
		return f.cancelErr
	}
	f.cancelledIDs = append(f.cancelledIDs, id)
	f.cancelledAt = append(f.cancelledAt, at)
	f.answers = append(f.answers, answer(f.cancelOrder, f.result))
	return nil
}

func (f *fakeRepo) CreateOrder(_ context.Context, o domain.ProductOrder, created func(domain.ProductOrder) domain.OutboxEvent) (domain.ProductOrder, error) {
	if f.createErr != nil {
		return domain.ProductOrder{}, f.createErr
	}
	f.created = append(f.created, o)
	f.events = append(f.events, created(o))
	return o, nil
}

func (f *fakeRepo) GetOrder(_ context.Context, id string) (domain.ProductOrder, error) {
	f.gotID = id
	if f.getErr != nil {
		return domain.ProductOrder{}, f.getErr
	}
	return domain.ProductOrder{ID: id}, nil
}

func (f *fakeRepo) PruneOutbox(context.Context, time.Time) (int64, error) { return 0, nil }

func (f *fakeRepo) ListOrders(_ context.Context, filter domain.OrderFilter, _, _ int) ([]domain.ProductOrder, error) {
	f.filter = filter
	return f.orders, f.listErr
}

func TestCreateOrder_StoresAnAcknowledgedOrderAndRepliesWithSagaAndOrderId(t *testing.T) {
	repo := &fakeRepo{}
	uc := NewOrderUseCase(repo)
	sagaID := uuid.NewString()

	err := uc.CreateOrder(context.Background(), domain.CreateCommand{SagaID: sagaID, CartID: "c1", CustomerID: "cust-1", Cart: []byte(`{}`)})

	require.NoError(t, err)
	require.Len(t, repo.created, 1)
	order := repo.created[0]
	assert.Equal(t, domain.StateAcknowledged, order.State)
	require.Len(t, repo.events, 1)
	evt := repo.events[0]
	assert.Equal(t, rabbitmq.EvtOrderManagementCreated, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	var body struct {
		SagaID     string `json:"sagaId"`
		OrderID    string `json:"orderId"`
		CustomerID string `json:"customerId"`
	}
	require.NoError(t, json.Unmarshal(evt.Payload, &body))
	assert.Equal(t, sagaID, body.SagaID, "the command's sagaId is echoed")
	assert.Equal(t, "cust-1", body.CustomerID, "the order's customer is carried for Customer Engagement")
	assert.Equal(t, order.ID, body.OrderID)
	_, err = uuid.Parse(body.OrderID)
	assert.NoError(t, err, "orderId is a UUID")
}

func TestCreateOrder_RejectsAnInvalidSagaIdWithoutStoring(t *testing.T) {
	repo := &fakeRepo{}

	err := NewOrderUseCase(repo).CreateOrder(context.Background(), domain.CreateCommand{SagaID: "SAGA_1"})

	require.ErrorIs(t, err, domain.ErrInvalidCommand)
	assert.Empty(t, repo.created)
}

func TestCreateOrder_ReturnsRepositoryFailures(t *testing.T) {
	boom := errors.New("db down")

	err := NewOrderUseCase(&fakeRepo{createErr: boom}).CreateOrder(context.Background(), domain.CreateCommand{SagaID: uuid.NewString()})

	assert.ErrorIs(t, err, boom)
}

func TestCreateOrder_UsesItsClock(t *testing.T) {
	repo := &fakeRepo{}
	uc := &orderUseCase{repo: repo, now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }}

	require.NoError(t, uc.CreateOrder(context.Background(), domain.CreateCommand{SagaID: uuid.NewString()}))

	assert.Equal(t, 2026, repo.created[0].CreatedAt.Year())
	assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), repo.events[0].CreatedAt, "the reply is stamped by the same clock")
}

func TestCancelOrder_StampsTheAnswerWithItsClock(t *testing.T) {
	repo := &fakeRepo{result: domain.CancelResultCancelled}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	uc := &orderUseCase{repo: repo, now: func() time.Time { return at }}

	require.NoError(t, uc.CancelOrder(context.Background(), domain.CancelCommand{SagaID: uuid.NewString(), OrderID: uuid.NewString()}))

	assert.Equal(t, at, repo.answers[0].CreatedAt)
	assert.Equal(t, at, repo.cancelledAt[0], "the order is stamped by the same clock")
}

func TestGetOrder_NonUUIDIdIsNotFoundWithoutAQuery(t *testing.T) {
	repo := &fakeRepo{}
	uc := NewOrderUseCase(repo)

	_, err := uc.GetOrder(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, repo.gotID)

	id := uuid.NewString()
	o, err := uc.GetOrder(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, id, o.ID)
}

func TestListOrders_PassesThrough(t *testing.T) {
	repo := &fakeRepo{orders: []domain.ProductOrder{{ID: "a"}}}
	filter := domain.OrderFilter{Kind: domain.KindTermination, Fulfilment: domain.FulfilmentFailed}
	got, err := NewOrderUseCase(repo).ListOrders(context.Background(), filter, 0, 10)
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, filter, repo.filter)
}

func TestListOrders_RefusesAnUnknownFilter(t *testing.T) {
	repo := &fakeRepo{}
	uc := NewOrderUseCase(repo)
	for _, f := range []domain.OrderFilter{{Kind: "x"}, {Fulfilment: "x"}} {
		_, err := uc.ListOrders(context.Background(), f, 0, 10)
		require.ErrorIs(t, err, domain.ErrInvalidRequest)
	}
}

func TestCancelOrder_AnswersWithTheCommandsIdsAndTheResult(t *testing.T) {
	for _, result := range []string{domain.CancelResultCancelled, domain.CancelResultAlreadyCancelled, domain.CancelResultNotFound} {
		repo := &fakeRepo{result: result, cancelOrder: domain.ProductOrder{CustomerID: "cust-1"}}
		sagaID, orderID := uuid.NewString(), uuid.NewString()

		err := NewOrderUseCase(repo).CancelOrder(context.Background(), domain.CancelCommand{SagaID: sagaID, OrderID: orderID, Reason: "SagaTimedOut"})

		require.NoError(t, err)
		assert.Equal(t, []string{orderID}, repo.cancelledIDs)
		require.Len(t, repo.answers, 1)
		assert.Equal(t, rabbitmq.EvtOrderManagementCancelled, repo.answers[0].Topic)
		assert.Equal(t, domain.OutboxStatusPending, repo.answers[0].Status)
		assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"`+orderID+`","customerId":"cust-1","result":"`+result+`"}`, string(repo.answers[0].Payload))
	}
}

func TestCancelOrder_ANonUUIDOrderIdIsLookedUpAsTheNilUUIDAndEchoedInTheAnswer(t *testing.T) {
	repo := &fakeRepo{result: domain.CancelResultNotFound}
	sagaID := uuid.NewString()

	err := NewOrderUseCase(repo).CancelOrder(context.Background(), domain.CancelCommand{SagaID: sagaID, OrderID: "nope"})

	require.NoError(t, err)
	assert.Equal(t, []string{uuid.Nil.String()}, repo.cancelledIDs)
	assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"nope","customerId":"","result":"not_found"}`, string(repo.answers[0].Payload))
}

func TestCancelOrder_RejectsAnInvalidSagaIdWithoutAnAnswer(t *testing.T) {
	repo := &fakeRepo{}

	err := NewOrderUseCase(repo).CancelOrder(context.Background(), domain.CancelCommand{SagaID: "SAGA_1", OrderID: uuid.NewString()})

	require.ErrorIs(t, err, domain.ErrInvalidCommand)
	assert.Empty(t, repo.answers)
}

func TestCancelOrder_ReturnsRepositoryFailures(t *testing.T) {
	boom := errors.New("db down")

	err := NewOrderUseCase(&fakeRepo{cancelErr: boom}).CancelOrder(context.Background(), domain.CancelCommand{SagaID: uuid.NewString(), OrderID: uuid.NewString()})

	assert.ErrorIs(t, err, boom)
}

func TestCompleteOrder_QueuesTheEventWithCustomerAndItems(t *testing.T) {
	orderID, sagaID := uuid.NewString(), uuid.NewString()
	repo := &fakeRepo{completeResult: domain.CompleteResultCompleted, completeOrder: domain.ProductOrder{
		ID: orderID, SagaID: sagaID, CartID: "cart-1", CustomerID: "cust-1",
		Cart: []byte(`{"id":"cart-1","items":[{"id":"i1","offeringId":"o1","quantity":2}]}`),
	}}

	err := NewOrderUseCase(repo).CompleteOrder(context.Background(), domain.CompleteCommand{OrderID: orderID})

	require.NoError(t, err)
	assert.Equal(t, []string{orderID}, repo.completedIDs)
	require.Len(t, repo.completed, 1)
	evt := repo.completed[0]
	assert.Equal(t, rabbitmq.EvtOrderManagementCompleted, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"`+orderID+`","cartId":"cart-1","customerId":"cust-1","items":[{"id":"i1","offeringId":"o1","quantity":2}]}`, string(evt.Payload))
}

func TestCompleteOrder_AnOrderWithoutItemsCompletesWithAnEmptyList(t *testing.T) {
	for _, cart := range []string{`{}`, `{"items":null}`} {
		repo := &fakeRepo{completeResult: domain.CompleteResultCompleted, completeOrder: domain.ProductOrder{ID: "o", Cart: []byte(cart)}}

		require.NoError(t, NewOrderUseCase(repo).CompleteOrder(context.Background(), domain.CompleteCommand{OrderID: uuid.NewString()}))

		var p struct {
			Items []any `json:"items"`
		}
		require.NoError(t, json.Unmarshal(repo.completed[0].Payload, &p))
		assert.NotNil(t, p.Items, cart)
		assert.Empty(t, p.Items)
	}
}

func TestCompleteOrder_RepeatedOrCancelledOrdersAreNotAnError(t *testing.T) {
	for _, result := range []string{domain.CompleteResultAlreadyCompleted, domain.CompleteResultCancelled, domain.CompleteResultRejected} {
		repo := &fakeRepo{completeResult: result}

		assert.NoError(t, NewOrderUseCase(repo).CompleteOrder(context.Background(), domain.CompleteCommand{OrderID: uuid.NewString()}))
	}
}

func TestCompleteOrder_RejectsANonUUIDOrderIdAndReturnsRepositoryFailures(t *testing.T) {
	repo := &fakeRepo{}
	err := NewOrderUseCase(repo).CompleteOrder(context.Background(), domain.CompleteCommand{OrderID: "nope"})
	require.ErrorIs(t, err, domain.ErrInvalidCommand)
	assert.Empty(t, repo.completedIDs)

	boom := errors.New("db down")
	err = NewOrderUseCase(&fakeRepo{completeErr: boom}).CompleteOrder(context.Background(), domain.CompleteCommand{OrderID: uuid.NewString()})
	assert.ErrorIs(t, err, boom)
}

func TestHoldOrder_StoresAHeldOrderAndRepliesHeldWithTheReasons(t *testing.T) {
	repo := &fakeRepo{}
	sagaID := uuid.NewString()
	cmd := domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: sagaID, CartID: "c1", CustomerID: "cust-1", Cart: []byte(`{}`)}, Reasons: []string{"ARREARS"}}

	require.NoError(t, NewOrderUseCase(repo).HoldOrder(context.Background(), cmd))

	require.Len(t, repo.created, 1)
	assert.Equal(t, domain.StateHeld, repo.created[0].State)
	require.Len(t, repo.events, 1)
	evt := repo.events[0]
	assert.Equal(t, rabbitmq.EvtOrderManagementHeld, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"`+repo.created[0].ID+`","customerId":"cust-1","reasons":["ARREARS"]}`, string(evt.Payload))
}

func TestHoldOrder_NoReasonsIsAnEmptyList(t *testing.T) {
	repo := &fakeRepo{}
	require.NoError(t, NewOrderUseCase(repo).HoldOrder(context.Background(), domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: uuid.NewString()}}))
	assert.Contains(t, string(repo.events[0].Payload), `"reasons":[]`)
	assert.Contains(t, string(repo.events[0].Payload), `"customerId":""`)
}

func TestHoldOrder_RejectsAnInvalidSagaIdAndReturnsRepositoryFailures(t *testing.T) {
	repo := &fakeRepo{}
	err := NewOrderUseCase(repo).HoldOrder(context.Background(), domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: "SAGA_1"}})
	require.ErrorIs(t, err, domain.ErrInvalidCommand)
	assert.Empty(t, repo.created)

	boom := errors.New("db down")
	err = NewOrderUseCase(&fakeRepo{createErr: boom}).HoldOrder(context.Background(), domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: uuid.NewString()}})
	assert.ErrorIs(t, err, boom)
}

func TestReviewOrder_AnswersWithTheOrdersSagaTheDecisionAndTheResult(t *testing.T) {
	for _, result := range []string{domain.ReviewResultApplied, domain.ReviewResultAlreadyApplied, domain.ReviewResultConflict} {
		orderID, sagaID := uuid.NewString(), uuid.NewString()
		repo := &fakeRepo{reviewResult: result, reviewOrder: domain.ProductOrder{ID: orderID, SagaID: sagaID, CustomerID: "cust-1"}}
		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		uc := &orderUseCase{repo: repo, now: func() time.Time { return at }}

		require.NoError(t, uc.ReviewOrder(context.Background(), domain.ReviewCommand{OrderID: orderID, Decision: domain.DecisionRejected, Reason: "fraud"}))

		assert.Equal(t, []string{orderID}, repo.reviewedIDs)
		assert.Equal(t, []string{domain.DecisionRejected}, repo.reviewedBy)
		assert.Equal(t, []time.Time{at}, repo.reviewedAt)
		require.Len(t, repo.reviewEvents, 1)
		evt := repo.reviewEvents[0]
		assert.Equal(t, rabbitmq.EvtOrderManagementReviewed, evt.Topic)
		assert.Equal(t, domain.OutboxStatusPending, evt.Status)
		assert.Equal(t, at, evt.CreatedAt)
		assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"`+orderID+`","customerId":"cust-1","decision":"rejected","result":"`+result+`","reason":"fraud"}`, string(evt.Payload))
	}
}

func TestReviewOrder_WithoutAReasonTheAnswerCarriesNone(t *testing.T) {
	orderID := uuid.NewString()
	repo := &fakeRepo{reviewResult: domain.ReviewResultApplied, reviewOrder: domain.ProductOrder{ID: orderID, SagaID: uuid.NewString()}}
	require.NoError(t, NewOrderUseCase(repo).ReviewOrder(context.Background(), domain.ReviewCommand{OrderID: orderID, Decision: domain.DecisionApproved}))
	assert.NotContains(t, string(repo.reviewEvents[0].Payload), "reason")
}

func TestReviewOrder_RejectsAnInvalidCommandAndReturnsRepositoryFailures(t *testing.T) {
	repo := &fakeRepo{}
	err := NewOrderUseCase(repo).ReviewOrder(context.Background(), domain.ReviewCommand{OrderID: "nope", Decision: domain.DecisionApproved})
	require.ErrorIs(t, err, domain.ErrInvalidCommand)
	assert.Empty(t, repo.reviewedIDs)

	err = NewOrderUseCase(&fakeRepo{reviewErr: domain.ErrNotFound}).ReviewOrder(context.Background(), domain.ReviewCommand{OrderID: uuid.NewString(), Decision: domain.DecisionApproved})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// TestHeldAndReviewedMatchTheDocumentedContract pins evt.order.management.held and .reviewed: the
// documented keys are the published keys (an optional key may be absent), so a consumer cannot be
// surprised by an undocumented field.
func TestHeldAndReviewedMatchTheDocumentedContract(t *testing.T) {
	var iface map[string]struct {
		Description string         `json:"description"`
		Payload     map[string]any `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &iface))
	for _, topic := range []string{rabbitmq.CmdOrderManagementHold, rabbitmq.CmdOrderManagementReview, rabbitmq.EvtOrderManagementHeld, rabbitmq.EvtOrderManagementReviewed} {
		require.Contains(t, iface, topic)
	}
	assert.Contains(t, iface[rabbitmq.CmdOrderManagementHold].Description, "q.order.management")
	assert.Contains(t, iface[rabbitmq.CmdOrderManagementReview].Description, "q.order.management")
	for _, result := range []string{domain.ReviewResultApplied, domain.ReviewResultAlreadyApplied, domain.ReviewResultConflict} {
		assert.Contains(t, iface[rabbitmq.EvtOrderManagementReviewed].Payload["result"], result)
	}

	keys := func(raw []byte) []string {
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		return out
	}
	documented := func(topic string, withOptional bool) []string {
		var out []string
		for k := range iface[topic].Payload {
			name, optional := strings.CutSuffix(k, "?")
			if !optional || withOptional {
				out = append(out, name)
			}
		}
		return out
	}

	repo := &fakeRepo{}
	require.NoError(t, NewOrderUseCase(repo).HoldOrder(context.Background(), domain.HoldCommand{CreateCommand: domain.CreateCommand{SagaID: uuid.NewString()}}))
	assert.ElementsMatch(t, documented(rabbitmq.EvtOrderManagementHeld, true), keys(repo.events[0].Payload))

	orderID := uuid.NewString()
	repo = &fakeRepo{reviewResult: domain.ReviewResultApplied, reviewOrder: domain.ProductOrder{ID: orderID, SagaID: uuid.NewString()}}
	uc := NewOrderUseCase(repo)
	require.NoError(t, uc.ReviewOrder(context.Background(), domain.ReviewCommand{OrderID: orderID, Decision: domain.DecisionApproved}))
	require.NoError(t, uc.ReviewOrder(context.Background(), domain.ReviewCommand{OrderID: orderID, Decision: domain.DecisionRejected, Reason: "r"}))
	assert.ElementsMatch(t, documented(rabbitmq.EvtOrderManagementReviewed, false), keys(repo.reviewEvents[0].Payload))
	assert.ElementsMatch(t, documented(rabbitmq.EvtOrderManagementReviewed, true), keys(repo.reviewEvents[1].Payload))
}

func fulfilCmd(state string) domain.FulfilmentCommand {
	return domain.FulfilmentCommand{
		ServiceOrderID: uuid.NewString(), OrderID: uuid.NewString(), State: state, Reason: "no capacity",
		At: time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC),
	}
}

func TestRecordFulfilment_AppliedQueuesTheNotification(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 5, 0, 0, time.UTC)
	cmd := fulfilCmd(domain.FulfilmentFailed)
	order := domain.ProductOrder{
		ID: cmd.OrderID, SagaID: uuid.NewString(), CustomerID: "cust-1", State: domain.StateCompleted,
		Fulfilment: &domain.Fulfilment{ServiceOrderID: cmd.ServiceOrderID, State: cmd.State, Reason: cmd.Reason, At: cmd.At},
	}
	repo := &fakeRepo{fulfilResult: domain.FulfilmentApplied, fulfilOrder: order, fulfilPrev: domain.FulfilmentInProgress}
	uc := &orderUseCase{repo: repo, now: func() time.Time { return now }}

	require.NoError(t, uc.RecordFulfilment(context.Background(), cmd))

	assert.Equal(t, []domain.FulfilmentCommand{cmd}, repo.fulfilCmds)
	assert.Equal(t, []time.Time{now}, repo.fulfilAt)
	require.Len(t, repo.fulfilEvents, 1)
	evt := repo.fulfilEvents[0]
	assert.Equal(t, domain.EvtFulfilmentChanged, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	assert.True(t, evt.CreatedAt.Equal(now))
	assert.JSONEq(t, `{"sagaId":"`+order.SagaID+`","orderId":"`+order.ID+`","customerId":"cust-1","kind":"purchase","state":"completed",
		"serviceOrderId":"`+cmd.ServiceOrderID+`","fulfilmentState":"failed","previousFulfilmentState":"inProgress",
		"reason":"no capacity","fallout":true,"date":"2026-12-02T09:00:00Z"}`, string(evt.Payload))
}

func TestRecordFulfilment_AFailedTerminationIsAnAlertAndTheEventSaysItIsATermination(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	cmd := fulfilCmd(domain.FulfilmentFailed)
	order := domain.ProductOrder{ID: cmd.OrderID, Kind: domain.KindTermination, State: domain.StateCompleted,
		Fulfilment: &domain.Fulfilment{ServiceOrderID: cmd.ServiceOrderID, State: cmd.State, Reason: cmd.Reason, At: cmd.At}}
	repo := &fakeRepo{fulfilResult: domain.FulfilmentApplied, fulfilOrder: order}

	require.NoError(t, NewOrderUseCase(repo).RecordFulfilment(context.Background(), cmd))

	assert.Contains(t, logs.String(), "level=ERROR")
	assert.Contains(t, logs.String(), "alert="+AlertTerminationFailed)
	assert.Contains(t, logs.String(), "orderId="+cmd.OrderID)
	assert.Contains(t, logs.String(), "reasonLength=11")
	assert.NotContains(t, logs.String(), cmd.Reason, "the free-text reason is not logged: logs are not erasable")
	assert.Contains(t, string(repo.fulfilEvents[0].Payload), `"kind":"termination"`)

	// A purchase that failed stays the Warn it was; a termination that moves on is no alert.
	logs.Reset()
	order.Kind = ""
	repo.fulfilOrder = order
	require.NoError(t, NewOrderUseCase(repo).RecordFulfilment(context.Background(), cmd))
	assert.Contains(t, logs.String(), "level=WARN")
	assert.Contains(t, logs.String(), "reasonLength=11")
	assert.NotContains(t, logs.String(), cmd.Reason)
	assert.NotContains(t, logs.String(), "alert=")
	assert.Contains(t, string(repo.fulfilEvents[1].Payload), `"kind":"purchase"`)
}

func TestRecordFulfilment_TheFirstReportHasNoPreviousStateAndOnlyAFailedOneIsFallout(t *testing.T) {
	cmd := fulfilCmd(domain.FulfilmentAcknowledged)
	cmd.Reason = ""
	order := domain.ProductOrder{ID: cmd.OrderID, State: domain.StateCompleted,
		Fulfilment: &domain.Fulfilment{ServiceOrderID: cmd.ServiceOrderID, State: cmd.State, At: cmd.At}}
	repo := &fakeRepo{fulfilResult: domain.FulfilmentApplied, fulfilOrder: order}

	require.NoError(t, NewOrderUseCase(repo).RecordFulfilment(context.Background(), cmd))

	var body map[string]any
	require.NoError(t, json.Unmarshal(repo.fulfilEvents[0].Payload, &body))
	assert.NotContains(t, body, "previousFulfilmentState")
	assert.NotContains(t, body, "reason")
	assert.Equal(t, false, body["fallout"])
}

func TestRecordFulfilment_ARepeatOrAnOlderStateQueuesNothingAndIsNotAnError(t *testing.T) {
	for _, result := range []string{domain.FulfilmentDuplicate, domain.FulfilmentStale} {
		repo := &fakeRepo{fulfilResult: result}

		require.NoError(t, NewOrderUseCase(repo).RecordFulfilment(context.Background(), fulfilCmd(domain.FulfilmentInProgress)), result)

		assert.Len(t, repo.fulfilCmds, 1)
		assert.Empty(t, repo.fulfilEvents, result)
	}
}

func TestRecordFulfilment_RejectsAnInvalidEventAndReturnsRepositoryFailures(t *testing.T) {
	repo := &fakeRepo{}
	bad := fulfilCmd(domain.FulfilmentInProgress)
	bad.OrderID = "x"
	assert.ErrorIs(t, NewOrderUseCase(repo).RecordFulfilment(context.Background(), bad), domain.ErrInvalidCommand)
	assert.Empty(t, repo.fulfilCmds)

	boom := errors.New("db down")
	assert.ErrorIs(t, NewOrderUseCase(&fakeRepo{fulfilErr: boom}).RecordFulfilment(context.Background(), fulfilCmd(domain.FulfilmentInProgress)), boom)
}

// TestFulfilmentChangedMatchesTheDocumentedContract pins evt.order.management.fulfilment.changed:
// the keys docs/interfaces/order-management.json documents are exactly the keys the service
// publishes (for a failed order after an inProgress one, which carries every optional key).
func TestFulfilmentChangedMatchesTheDocumentedContract(t *testing.T) {
	var iface map[string]struct {
		Payload map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &iface))
	var documented []string
	for k := range iface[domain.EvtFulfilmentChanged].Payload {
		documented = append(documented, k)
	}
	require.NotEmpty(t, documented)

	cmd := fulfilCmd(domain.FulfilmentFailed)
	repo := &fakeRepo{fulfilResult: domain.FulfilmentApplied, fulfilPrev: domain.FulfilmentInProgress, fulfilOrder: domain.ProductOrder{
		ID: cmd.OrderID, SagaID: uuid.NewString(), State: domain.StateCompleted,
		Fulfilment: &domain.Fulfilment{ServiceOrderID: cmd.ServiceOrderID, State: cmd.State, Reason: cmd.Reason, At: cmd.At},
	}}
	require.NoError(t, NewOrderUseCase(repo).RecordFulfilment(context.Background(), cmd))

	var published map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(repo.fulfilEvents[0].Payload, &published))
	keys := make([]string, 0, len(published))
	for k := range published {
		keys = append(keys, k)
	}
	assert.ElementsMatch(t, documented, keys)
}

func TestRequestCancel_QueuesTheCancelledEventWithTheOrdersOwnSagaAndCustomer(t *testing.T) {
	for _, result := range []string{domain.CancelResultCancelled, domain.CancelResultAlreadyCancelled} {
		order := domain.ProductOrder{ID: uuid.NewString(), SagaID: uuid.NewString(), CustomerID: "cust-1"}
		repo := &fakeRepo{requestResult: result, requestOrder: order}
		uc := NewOrderUseCase(repo)
		now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.FixedZone("x", 7200))
		uc.(*orderUseCase).now = func() time.Time { return now }

		got, err := uc.RequestCancel(context.Background(), domain.CancelRequest{OrderID: order.ID, Reason: "moved house"})

		require.NoError(t, err)
		assert.Equal(t, result, got)
		assert.Equal(t, []string{order.ID}, repo.requestedIDs)
		assert.Equal(t, []time.Time{now}, repo.requestedAt)
		require.Len(t, repo.requestEvents, 1)
		evt := repo.requestEvents[0]
		assert.Equal(t, rabbitmq.EvtOrderManagementCancelled, evt.Topic)
		assert.Equal(t, domain.OutboxStatusPending, evt.Status)
		assert.Equal(t, now.UTC(), evt.CreatedAt)
		assert.NotEmpty(t, evt.ID)
		assert.JSONEq(t, `{"sagaId":"`+order.SagaID+`","orderId":"`+order.ID+`","customerId":"cust-1","result":"`+result+`","reason":"moved house"}`, string(evt.Payload))
	}
}

func TestRequestCancel_TheReasonIsAbsentWhenNoneWasGiven(t *testing.T) {
	order := domain.ProductOrder{ID: uuid.NewString(), SagaID: uuid.NewString(), CustomerID: "c"}
	repo := &fakeRepo{requestResult: domain.CancelResultCancelled, requestOrder: order}

	_, err := NewOrderUseCase(repo).RequestCancel(context.Background(), domain.CancelRequest{OrderID: order.ID})

	require.NoError(t, err)
	assert.JSONEq(t, `{"sagaId":"`+order.SagaID+`","orderId":"`+order.ID+`","customerId":"c","result":"cancelled"}`, string(repo.requestEvents[0].Payload))
}

func TestRequestCancel_ANonUUIDIdNamesNoOrderAndReachesNoRepository(t *testing.T) {
	repo := &fakeRepo{}

	_, err := NewOrderUseCase(repo).RequestCancel(context.Background(), domain.CancelRequest{OrderID: "nope"})

	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, repo.requestedIDs)
}

func TestRequestCancel_PassesTheRepositoryFailuresOn(t *testing.T) {
	for _, want := range []error{domain.ErrNotFound, domain.ErrNotCancellable, errors.New("db down")} {
		_, err := NewOrderUseCase(&fakeRepo{requestErr: want}).RequestCancel(context.Background(), domain.CancelRequest{OrderID: uuid.NewString()})
		require.ErrorIs(t, err, want)
	}
}

func installCmd() domain.InstallationCommand {
	return domain.InstallationCommand{
		WorkOrderID: uuid.NewString(), AppointmentID: uuid.NewString(), OrderID: uuid.NewString(),
		State: domain.WorkOrderStateCompleted, CompletedAt: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}
}

func TestRecordInstallation_AppliedQueuesTheNotification(t *testing.T) {
	now := time.Date(2026, 12, 3, 10, 5, 0, 0, time.UTC)
	cmd := installCmd()
	order := domain.ProductOrder{
		ID: cmd.OrderID, SagaID: uuid.NewString(), CustomerID: "cust-1", State: domain.StateCompleted,
		Installation: &domain.Installation{WorkOrderID: cmd.WorkOrderID, CompletedAt: cmd.CompletedAt},
	}
	repo := &fakeRepo{installResult: domain.InstallationApplied, installState: domain.StateCompleted, installOrder: order}
	uc := &orderUseCase{repo: repo, now: func() time.Time { return now }}

	require.NoError(t, uc.RecordInstallation(context.Background(), cmd))

	assert.Equal(t, []domain.InstallationCommand{cmd}, repo.installCmds)
	assert.Equal(t, []time.Time{now}, repo.installAt)
	require.Len(t, repo.installEvents, 1)
	evt := repo.installEvents[0]
	assert.Equal(t, domain.EvtInstallationCompleted, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	assert.True(t, evt.CreatedAt.Equal(now))
	assert.JSONEq(t, `{"sagaId":"`+order.SagaID+`","orderId":"`+order.ID+`","customerId":"cust-1","state":"completed",
		"workOrderId":"`+cmd.WorkOrderID+`","appointmentId":"`+cmd.AppointmentID+`","date":"2026-12-03T10:00:00Z"}`, string(evt.Payload))
}

func TestRecordInstallation_ARepeatOrASecondVisitQueuesNothingAndIsNotAnError(t *testing.T) {
	for _, result := range []string{domain.InstallationDuplicate, domain.InstallationOther} {
		repo := &fakeRepo{installResult: result}

		require.NoError(t, NewOrderUseCase(repo).RecordInstallation(context.Background(), installCmd()), result)

		assert.Len(t, repo.installCmds, 1)
		assert.Empty(t, repo.installEvents, result)
	}
}

func TestRecordInstallation_ACancelledOrderIsStillRecorded(t *testing.T) {
	cmd := installCmd()
	repo := &fakeRepo{installResult: domain.InstallationApplied, installState: domain.StateCancelled, installOrder: domain.ProductOrder{
		ID: cmd.OrderID, State: domain.StateCancelled, Installation: &domain.Installation{WorkOrderID: cmd.WorkOrderID, CompletedAt: cmd.CompletedAt},
	}}

	require.NoError(t, NewOrderUseCase(repo).RecordInstallation(context.Background(), cmd))

	assert.Len(t, repo.installEvents, 1, "the visit happened: the fact is recorded and announced")
}

func TestRecordInstallation_AVisitOfNoProductOrderIsIgnoredAndFailuresAreReturned(t *testing.T) {
	repo := &fakeRepo{}
	byHand := installCmd()
	byHand.OrderID = ""
	require.NoError(t, NewOrderUseCase(repo).RecordInstallation(context.Background(), byHand))
	assert.Empty(t, repo.installCmds, "no product order: nothing is looked up")

	bad := installCmd()
	bad.State = "inProgress"
	assert.ErrorIs(t, NewOrderUseCase(repo).RecordInstallation(context.Background(), bad), domain.ErrInvalidCommand)

	boom := errors.New("db down")
	assert.ErrorIs(t, NewOrderUseCase(&fakeRepo{installErr: boom}).RecordInstallation(context.Background(), installCmd()), boom)
}

// TestInstallationCompletedMatchesTheDocumentedContract pins evt.order.management.installation.completed:
// the keys docs/interfaces/order-management.json documents are exactly the keys the service publishes.
func TestInstallationCompletedMatchesTheDocumentedContract(t *testing.T) {
	var iface map[string]struct {
		Payload map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &iface))
	var documented []string
	for k := range iface[domain.EvtInstallationCompleted].Payload {
		documented = append(documented, k)
	}
	require.NotEmpty(t, documented)
	assert.Contains(t, iface, "evt.workorder.completed", "the consumed event is documented too")

	cmd := installCmd()
	repo := &fakeRepo{installResult: domain.InstallationApplied, installOrder: domain.ProductOrder{
		ID: cmd.OrderID, SagaID: uuid.NewString(), State: domain.StateCompleted,
		Installation: &domain.Installation{WorkOrderID: cmd.WorkOrderID, CompletedAt: cmd.CompletedAt},
	}}
	require.NoError(t, NewOrderUseCase(repo).RecordInstallation(context.Background(), cmd))

	var published map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(repo.installEvents[0].Payload, &published))
	keys := make([]string, 0, len(published))
	for k := range published {
		keys = append(keys, k)
	}
	assert.ElementsMatch(t, documented, keys)
}
