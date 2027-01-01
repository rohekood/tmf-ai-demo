package publisher_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

// cancelledWithLateResult cancels an order whose activation is requested and lets the completed
// result arrive late: a compensating deactivation is queued and recorded.
func cancelledWithLateResult(t *testing.T, f flow, external string) (domain.Order, domain.Activation) {
	t.Helper()
	o, _, err := f.uc.CreateOrder(userCtx(), request(external))
	require.NoError(t, err)
	f.allocate(t, o.ID)
	act := f.activations(t, o.ID)[0]
	_, err = f.uc.Transition(userCtx(), domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateCancelled, Reason: "operator"})
	require.NoError(t, err)
	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{ExternalID: act.ExternalID, State: domain.ActivationCompleted}))
	return o, act
}

func (f flow) compensation(t *testing.T, externalID string) domain.Compensation {
	t.Helper()
	var got domain.Compensation
	require.NoError(t, repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error {
		var err error
		got, err = repository.NewRepo(f.db).FindCompensation(ctx, externalID, false)
		return err
	}))
	return got
}

func TestCompensation_ALateResultIsRecordedWithItsDeactivationInOneTransaction(t *testing.T) {
	f := timeoutFlow(newDB(t), publisher.NewOutboxPublisher(), &offset{})

	o, act := cancelledWithLateResult(t, f, "po-1")

	undo := f.commandsOf(t, domain.CmdServiceDeactivationCreate)
	require.Len(t, undo, 1)
	c := f.compensation(t, act.ExternalID+":undo")
	assert.Equal(t, domain.CompensationRequested, c.State)
	assert.Equal(t, act.ExternalID, c.ActivationExternalID)
	assert.Equal(t, o.ID, c.ServiceOrderID)
	// A redelivery queues nothing more.
	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{ExternalID: act.ExternalID, State: domain.ActivationCompleted}))
	assert.Len(t, f.commandsOf(t, domain.CmdServiceDeactivationCreate), 1)
}

func TestCompensation_AFailedResultQueuesOneJeopardyAlert(t *testing.T) {
	f := timeoutFlow(newDB(t), publisher.NewOutboxPublisher(), &offset{})
	o, act := cancelledWithLateResult(t, f, "po-1")

	fail := domain.ActivationResult{ExternalID: act.ExternalID + ":undo", Deactivation: true, State: domain.ActivationFailed, Reason: "NMS refused"}
	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), fail))
	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), fail))

	assert.Equal(t, domain.CompensationFailed, f.compensation(t, act.ExternalID+":undo").State)
	alerts := f.commandsOf(t, domain.EvtServiceOrderJeopardyAlert)
	require.Len(t, alerts, 1, "raised once, in the transaction that recorded the failure")
	assert.JSONEq(t, `{"serviceOrderJeopardyAlert":{"id":"`+act.ExternalID+`:undo","jeopardyType":"compensationFailed",
		"exception":"deactivationFailed","message":"NMS refused","name":"Configuration of a late service activation stays on the network",
		"serviceOrder":{"id":"`+o.ID+`","@referredType":"ServiceOrder"},"serviceOrderItemId":"i1.2","activationExternalId":"`+act.ExternalID+`",
		"state":"failed","attempts":1,"alertDate":"`+now.UTC().Format("2006-01-02T15:04:05.999999Z07:00")+`"}}`, alerts[0])
}

func TestCompensation_AFailedResultOfAForeignIDIsNoAlert(t *testing.T) {
	f := timeoutFlow(newDB(t), publisher.NewOutboxPublisher(), &offset{})
	cancelledWithLateResult(t, f, "po-1")

	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{
		ExternalID: "somebody-else:undo", Deactivation: true, State: domain.ActivationFailed, Reason: "x"}))

	assert.Empty(t, f.commandsOf(t, domain.EvtServiceOrderJeopardyAlert))
}

func TestCompensation_AnUnansweredDeactivationIsResentBoundedlyThenAbandonedWithAnAlert(t *testing.T) {
	clk := &offset{}
	f := timeoutFlow(newDB(t), publisher.NewOutboxPublisher(), clk)
	_, act := cancelledWithLateResult(t, f, "po-1")
	id := act.ExternalID + ":undo"

	for i := 2; i <= domain.MaxCompensationAttempts; i++ {
		clk.d.Add(int64(fulfilmentLimit + time.Minute))
		retried, abandoned, err := f.uc.RetryCompensations(userCtx(), fulfilmentLimit)
		require.NoError(t, err)
		assert.Equal(t, []int{1, 0}, []int{retried, abandoned})
		assert.Equal(t, i, f.compensation(t, id).Attempts)
	}
	undo := f.commandsOf(t, domain.CmdServiceDeactivationCreate)
	assert.Len(t, undo, domain.MaxCompensationAttempts, "one command per attempt, all under the same key")
	assert.Equal(t, undo[0], undo[len(undo)-1])

	clk.d.Add(int64(fulfilmentLimit + time.Minute))
	retried, abandoned, err := f.uc.RetryCompensations(userCtx(), fulfilmentLimit)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1}, []int{retried, abandoned})
	assert.Equal(t, domain.CompensationAbandoned, f.compensation(t, id).State)
	alerts := f.commandsOf(t, domain.EvtServiceOrderJeopardyAlert)
	require.Len(t, alerts, 1)
	assert.Contains(t, alerts[0], `"exception": "deactivationUnanswered"`)
	assert.Len(t, f.commandsOf(t, domain.CmdServiceDeactivationCreate), domain.MaxCompensationAttempts, "nothing sent beyond the bound")

	// An answer resolves one that is still requested: nothing is resent.
	clk2 := &offset{}
	f2 := timeoutFlow(newDB(t), publisher.NewOutboxPublisher(), clk2)
	_, act2 := cancelledWithLateResult(t, f2, "po-2")
	require.NoError(t, f2.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{ExternalID: act2.ExternalID + ":undo", Deactivation: true, State: domain.ActivationCompleted}))
	clk2.d.Add(int64(fulfilmentLimit + time.Minute))
	retried, abandoned, err = f2.uc.RetryCompensations(userCtx(), fulfilmentLimit)
	require.NoError(t, err)
	assert.Zero(t, retried+abandoned)
}
