package rabbitmq

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"tmf/services/party-management/internal/domain"
)

// replyQueue returns the name of a queue that receives the replies of this test's commands and
// a function that waits for the next one.
func (s *IntegrationTestSuite) replyQueue(t *testing.T) (string, func() map[string]any) {
	t.Helper()
	q, err := s.channel.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	msgs, err := s.channel.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)
	return q.Name, func() map[string]any {
		select {
		case m := <-msgs:
			var reply map[string]any
			require.NoError(t, json.Unmarshal(m.Body, &reply))
			return reply
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for the create reply")
			return nil
		}
	}
}

func partyRows(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, sharedDB.Table(table).Count(&n).Error)
	return n
}

// The same id-less delivery handled twice (a redelivery after a lost ack, or a retry) creates one
// party and replies with the same success both times, for an Individual and an Organization.
func TestIntegration_CreateRedeliveryWithoutIDIsIdempotent(t *testing.T) {
	cases := []struct {
		name    string
		payload map[string]any
		table   string
	}{
		{"individual", map[string]any{"@type": "Individual", "givenName": "Re", "familyName": "Delivered",
			"contactMediums": []map[string]any{{"mediumType": "email", "value": "redelivered@example.com"}}}, "individuals"},
		{"organization", map[string]any{"@type": "Organization", "tradingName": "ReDelivered Corp"}, "organizations"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			suite := setupTestSuite(t)
			queue, nextReply := suite.replyQueue(t)
			body, err := json.Marshal(tc.payload)
			require.NoError(t, err)
			d := amqp.Delivery{Body: body, ReplyTo: queue, CorrelationId: "corr-party-" + tc.name}

			require.NoError(t, suite.Handlers.HandleCreateParty(context.Background(), d))
			require.NoError(t, suite.Handlers.HandleCreateParty(context.Background(), d))

			first, second := nextReply(), nextReply()
			assert.NotEmpty(t, first["id"], "first delivery replies with the created party: %v", first)
			assert.Equal(t, first["id"], second["id"], "the redelivery replies with the same success, not a conflict: %v", second)
			assert.Equal(t, first, second, "the redelivery reply equals the first reply in shape (timestamps, nested lists, nil vs empty)")
			assert.EqualValues(t, 1, partyRows(t, "parties"), "same delivery handled twice yields one row")
			assert.EqualValues(t, 1, partyRows(t, tc.table))
		})
	}
}

// A different message (another correlation id) is a different create.
func TestIntegration_CreateDifferentMessagesCreateDifferentParties(t *testing.T) {
	suite := setupTestSuite(t)
	body := []byte(`{"@type":"Organization","tradingName":"Twin Corp"}`)
	for _, corr := range []string{"corr-a", "corr-b"} {
		require.NoError(t, suite.Handlers.HandleCreateParty(context.Background(), amqp.Delivery{Body: body, CorrelationId: corr}))
	}
	assert.EqualValues(t, 2, partyRows(t, "parties"))
}

// A redelivery that carries a caller-supplied id keeps conflicting on the primary key.
func TestIntegration_CreateRedeliveryWithCallerIDStillConflicts(t *testing.T) {
	suite := setupTestSuite(t)
	d := amqp.Delivery{Body: []byte(`{"@type":"Organization","id":"org-caller-1","tradingName":"Caller Corp"}`), CorrelationId: "corr-caller"}

	require.NoError(t, suite.Handlers.HandleCreateParty(context.Background(), d))
	err := suite.Handlers.HandleCreateParty(context.Background(), d)

	require.Error(t, err)
	code, _ := classifyError(err)
	assert.Equal(t, CodeAlreadyExists, code)
	assert.EqualValues(t, 1, partyRows(t, "parties"))
}

// A unique violation on a derived id with no stored row under it is not a redelivery of this
// create (for example the email index): it stays a failure.
func TestHandleCreateParty_DuplicateDerivedIDWithoutStoredRowFails(t *testing.T) {
	dup := &pgconn.PgError{Code: pgUniqueViolation}
	for _, tc := range []struct{ name, body, create, get string }{
		{"individual", `{"@type":"Individual","givenName":"x"}`, "CreateIndividual", "GetIndividual"},
		{"organization", `{"@type":"Organization","tradingName":"x"}`, "CreateOrganization", "GetOrganization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			repo.On(tc.create, testifymock.Anything, testifymock.Anything).Return(dup)
			repo.On(tc.get, testifymock.Anything, testifymock.Anything).Return(nil, domain.ErrNotFound)

			err := h.HandleCreateParty(context.Background(), amqp.Delivery{Body: []byte(tc.body), CorrelationId: "corr"})

			require.ErrorIs(t, err, dup)
		})
	}
}

// Two different messages (different correlation ids) that create parties with the same contact
// email collide on the email index, not on a derived id: the loser is answered with the original
// ALREADY_EXISTS (no party row under its derived id exists to reply with), and the first party is
// neither replaced nor returned.
func TestIntegration_CreateSameEmailDifferentMessagesIsAlreadyExists(t *testing.T) {
	email := func(v string) []map[string]any {
		return []map[string]any{{"mediumType": "email", "value": v}}
	}
	cases := []struct {
		name          string
		first, second map[string]any
	}{
		{"individual then individual",
			map[string]any{"@type": "Individual", "givenName": "First", "contactMediums": email("shared@example.com")},
			map[string]any{"@type": "Individual", "givenName": "Second", "contactMediums": email("shared@example.com")}},
		{"organization then organization (case differs)",
			map[string]any{"@type": "Organization", "tradingName": "First Corp", "contactMediums": email("shared@example.com")},
			map[string]any{"@type": "Organization", "tradingName": "Second Corp", "contactMediums": email("SHARED@example.com")}},
		{"individual then organization",
			map[string]any{"@type": "Individual", "givenName": "First", "contactMediums": email("shared@example.com")},
			map[string]any{"@type": "Organization", "tradingName": "Second Corp", "contactMediums": email("shared@example.com")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			suite := setupTestSuite(t)
			queue, nextReply := suite.replyQueue(t)
			send := func(payload map[string]any, corr string) error {
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				return suite.Handlers.HandleCreateParty(context.Background(), amqp.Delivery{Body: body, ReplyTo: queue, CorrelationId: corr})
			}

			require.NoError(t, send(tc.first, "corr-email-1"))
			firstReply := nextReply()
			require.NotEmpty(t, firstReply["id"])

			err := send(tc.second, "corr-email-2")

			require.Error(t, err)
			code, _ := classifyError(err)
			assert.Equal(t, CodeAlreadyExists, code, "the email-index violation is the original conflict: %v", err)
			assert.EqualValues(t, 1, partyRows(t, "parties"), "the colliding create stored nothing")
			var stored []string
			require.NoError(t, sharedDB.Table("parties").Pluck("id", &stored).Error)
			assert.Equal(t, []string{firstReply["id"].(string)}, stored, "only the first party exists")
		})
	}
}

// The same correlation id on an Individual create and an Organization create is two different
// creates (the entity kind is part of the derived id). Both parties share the parties table, so
// a derived id that ignored the kind would make the second a primary key conflict.
func TestIntegration_SameCorrelationIDForIndividualAndOrganizationCreatesTwoParties(t *testing.T) {
	suite := setupTestSuite(t)
	queue, nextReply := suite.replyQueue(t)
	send := func(payload string) {
		require.NoError(t, suite.Handlers.HandleCreateParty(context.Background(),
			amqp.Delivery{Body: []byte(payload), ReplyTo: queue, CorrelationId: "one-correlation-id"}))
	}

	send(`{"@type":"Individual","givenName":"Kind"}`)
	individual := nextReply()
	send(`{"@type":"Organization","tradingName":"Kind Corp"}`)
	organization := nextReply()

	assert.Equal(t, "Individual", individual["@type"])
	assert.Equal(t, "Organization", organization["@type"], "the organization is not answered with the individual's stored row: %v", organization)
	assert.NotEqual(t, individual["id"], organization["id"])
	assert.EqualValues(t, 2, partyRows(t, "parties"))
	assert.EqualValues(t, 1, partyRows(t, "individuals"))
	assert.EqualValues(t, 1, partyRows(t, "organizations"))
}
