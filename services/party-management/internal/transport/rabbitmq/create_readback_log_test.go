package rabbitmq

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The create committed but the read-back failed: the handler still succeeds (replying with the
// built entity) and logs a warning that names the party and the error.
func TestHandleCreateParty_ReadBackFailureIsLogged(t *testing.T) {
	for _, tc := range []struct{ name, body, create, get string }{
		{"individual", `{"@type":"Individual","id":"p-ind","givenName":"x"}`, "CreateIndividual", "GetIndividual"},
		{"organization", `{"@type":"Organization","id":"p-org","tradingName":"x"}`, "CreateOrganization", "GetOrganization"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			h, repo, pub := setupHandlerWithMocks()
			repo.On(tc.create, testifymock.Anything, testifymock.Anything).Return(nil)
			repo.On(tc.get, testifymock.Anything, testifymock.Anything).Return(nil, errors.New("replica gone"))
			pub.On("Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything).Return(nil).Maybe()

			err := h.HandleCreateParty(context.Background(), amqp.Delivery{Body: []byte(tc.body)})

			require.NoError(t, err)
			assert.Contains(t, logs.String(), "level=WARN")
			assert.Contains(t, logs.String(), "read-back failed")
			assert.Contains(t, logs.String(), "party_id=p-")
			assert.Contains(t, logs.String(), "replica gone")
		})
	}
}
