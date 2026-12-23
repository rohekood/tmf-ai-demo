package rabbitmq

import "github.com/google/uuid"

// createIDNamespace scopes the UUIDv5 ids derived by DeriveCreateID.
var createIDNamespace = uuid.MustParse("b3a9c1d2-7e4f-4a68-9d15-2c0f8e6b5a73")

// DeriveCreateID returns the id a create command gives the entity it creates when the
// payload carries no id. It is a UUIDv5 of the AMQP correlation id of the message and
// the entity kind (scope, for example "catalog.offering"), so a redelivery or in-process
// retry of the same message (same correlation id) maps to the same id, and the row that
// the first delivery inserted is found again instead of duplicated.
//
// correlationID must be the AMQP correlation id (ContextKeyAMQPCorrelationID, which RPCClient
// sets to a fresh UUID per request), not the X-Correlation-ID header: the header is propagated
// across the commands of one flow and would give two creates in that flow the same id.
//
// Without a correlation id (the RPC client's fire-and-forget publish sets none) there is nothing
// stable to derive from, so a random id is returned and a redelivery still creates a duplicate.
// Publisher.Publish does set one, copied from the flow-wide X-Correlation-ID header, so a create
// sent that way would share an id across a flow.
func DeriveCreateID(scope, correlationID string) string {
	if correlationID == "" {
		return uuid.New().String()
	}
	return uuid.NewSHA1(createIDNamespace, []byte(scope+"|"+correlationID)).String()
}
