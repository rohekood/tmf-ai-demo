package rabbitmq

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/party-management/internal/domain"
)

// confirmationQueue binds a queue to the privacy exchange, the way Customer Management's completion
// ledger queue is, and returns the channel its deliveries come on.
func confirmationQueue(t *testing.T, suite *IntegrationTestSuite) <-chan amqp.Delivery {
	t.Helper()
	q, err := suite.channel.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, suite.channel.QueueBind(q.Name, erasure.ConfirmationRoutingKey, erasure.ConfirmationExchange, false, nil))
	ch, err := suite.channel.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)
	return ch
}

func seedPerson(t *testing.T, suite *IntegrationTestSuite, id string) {
	t.Helper()
	ind := &domain.Individual{
		Party:     domain.Party{ID: id, Type: domain.PartyTypeIndividual, Status: "DeletionPending", CreatedAt: time.Now(), UpdatedAt: time.Now()},
		GivenName: "Zorqon", FamilyName: "Integration",
	}
	require.NoError(t, suite.Repo.CreateIndividual(context.Background(), ind))
}

// The finalisation of a deletion, end to end on a real database and broker: the person is erased,
// evt.party.deleted goes out as before, and the confirmation of the erase reaches privacy.events with
// the HMAC ref, never the id, and no user header even though the command carried the person's own id.
func TestIntegration_FinalizeDeletionConfirmsTheErase(t *testing.T) {
	suite := setupTestSuite(t)
	confirmations := confirmationQueue(t, suite)
	id := uuid.NewString()
	seedPerson(t, suite, id)

	body, _ := json.Marshal(DeletePartyPayload{ID: id})
	d := amqp.Delivery{Body: body, Headers: amqp.Table{"user": id}}
	require.NoError(t, suite.Handlers.HandleFinalizeDeletion(context.Background(), d))

	_, err := suite.Repo.GetParty(context.Background(), id)
	require.ErrorIs(t, err, domain.ErrNotFound)
	var routing []string
	for range 2 {
		evt := suite.waitForEvent(t, 3*time.Second)
		require.NotNil(t, evt)
		routing = append(routing, evt.RoutingKey)
		assert.Equal(t, id, evt.Headers["user"], "the events keep the user header the saga carried")
	}
	assert.ElementsMatch(t, []string{EvtPartyDeleted, EvtPartyStateChange}, routing)

	select {
	case msg := <-confirmations:
		var c erasure.Confirmation
		require.NoError(t, json.Unmarshal(msg.Body, &c))
		assert.Equal(t, testKeys.CustomerRef(id), c.CustomerRef)
		assert.Equal(t, "party-management", c.Service)
		assert.Equal(t, erasure.OutcomeErased, c.Outcome)
		assert.NotContains(t, string(msg.Body), id)
		for _, h := range []string{"user", "X-User-ID", "Authorization"} {
			assert.NotContains(t, msg.Headers, h, "the confirmation names no user")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the confirmation did not reach privacy.events")
	}
}

// The confirmation is published mandatory: while no queue is bound for it the relay keeps the row
// PENDING and retries, so it is never lost; once a queue exists it arrives.
func TestIntegration_ConfirmationIsRetriedUntilSomeoneListens(t *testing.T) {
	suite := setupTestSuite(t)
	id := uuid.NewString()
	seedPerson(t, suite, id)
	body, _ := json.Marshal(DeletePartyPayload{ID: id})
	require.NoError(t, suite.Handlers.HandleFinalizeDeletion(context.Background(), amqp.Delivery{Body: body}))

	time.Sleep(2 * time.Second) // several relay polls with nothing bound
	var pending int64
	require.NoError(t, suite.DB.Raw(`SELECT count(*) FROM outbox_events WHERE routing_key = ? AND status = 'PENDING'`, erasure.ConfirmationRoutingKey).Scan(&pending).Error)
	assert.EqualValues(t, 1, pending, "an unroutable confirmation stays PENDING")

	confirmations := confirmationQueue(t, suite)
	select {
	case msg := <-confirmations:
		assert.Contains(t, string(msg.Body), testKeys.CustomerRef(id))
	case <-time.After(10 * time.Second):
		t.Fatal("the confirmation was not retried once a queue was bound")
	}
	assert.Eventually(t, func() bool {
		var n int64
		_ = suite.DB.Raw(`SELECT count(*) FROM outbox_events WHERE routing_key = ? AND status = 'PUBLISHED'`, erasure.ConfirmationRoutingKey).Scan(&n).Error
		return n == 1
	}, 5*time.Second, 100*time.Millisecond)
}

// The purge command confirms through the same path, and its rerun confirms again.
func TestIntegration_PurgeConfirmsAndIsIdempotent(t *testing.T) {
	suite := setupTestSuite(t)
	confirmations := confirmationQueue(t, suite)
	id := uuid.NewString()
	ind := &domain.Individual{Party: domain.Party{ID: id, Type: domain.PartyTypeIndividual, Status: "Deleted"}, GivenName: "Zorqon"}
	require.NoError(t, suite.Repo.CreateIndividual(context.Background(), ind))

	body, _ := json.Marshal(DeletePartyPayload{ID: strings.ToUpper(id)})
	for range 2 {
		require.NoError(t, suite.Handlers.HandlePurgeParty(context.Background(), amqp.Delivery{Body: body}))
	}

	outcomes := map[erasure.Outcome]int{}
	for range 2 {
		select {
		case msg := <-confirmations:
			var c erasure.Confirmation
			require.NoError(t, json.Unmarshal(msg.Body, &c))
			outcomes[c.Outcome]++
		case <-time.After(5 * time.Second):
			t.Fatal("a purge did not confirm")
		}
	}
	assert.Equal(t, map[erasure.Outcome]int{erasure.OutcomeErased: 1, erasure.OutcomeNothingFound: 1}, outcomes)
	var rows int64
	require.NoError(t, suite.DB.Raw(`SELECT count(*) FROM parties`).Scan(&rows).Error)
	assert.Zero(t, rows)
}

// A late command of an erased person, end to end: the create is refused with a conflict and writes
// nothing.
func TestIntegration_CreateAfterTheEraseIsRefused(t *testing.T) {
	suite := setupTestSuite(t)
	id := uuid.NewString()
	seedPerson(t, suite, id)
	body, _ := json.Marshal(DeletePartyPayload{ID: id})
	require.NoError(t, suite.Handlers.HandleFinalizeDeletion(context.Background(), amqp.Delivery{Body: body}))

	create, _ := json.Marshal(map[string]any{"@type": "Individual", "id": id, "givenName": "Back", "familyName": "Again"})
	err := suite.Handlers.HandleCreateParty(context.Background(), amqp.Delivery{Body: create})

	require.ErrorIs(t, err, domain.ErrPartyErased)
	code, _ := classifyError(err)
	assert.Equal(t, CodeConflict, code, "not retried: the redelivery would end in the DLQ for ever")
	_, getErr := suite.Repo.GetParty(context.Background(), id)
	require.ErrorIs(t, getErr, domain.ErrNotFound)
}
