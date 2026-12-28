package erasure

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"tmf/pkg/rabbitmq"
)

// EraseFunc runs the whole erase of one customer in one local transaction (PERSONAL_DATA.md 4.3):
// the domain changes, the audit redaction, the outbox scrub, the tombstone and the confirmation. It
// must be idempotent: a second run for the same id finds nothing to change and still succeeds.
type EraseFunc func(ctx context.Context, customerID string) error

// ParseDeleted extracts the customer id from the body of evt.customer.deleted, {"id": "<id>"}. A body
// that is not a JSON object, an id that is not a string, is blank or is over MaxCustomerIDLength
// characters is wrapped with rabbitmq.Permanent: redelivery cannot fix it, so the consumer
// dead-letters it at once. Extra fields are ignored.
func ParseDeleted(payload []byte) (string, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", rabbitmq.Permanent(fmt.Errorf("evt.customer.deleted body is not a JSON object"))
	}
	var body struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(trimmed, &body); err != nil {
		return "", rabbitmq.Permanent(fmt.Errorf("evt.customer.deleted body: %w", err))
	}
	var id string
	if err := json.Unmarshal(body.ID, &id); err != nil {
		return "", rabbitmq.Permanent(fmt.Errorf("evt.customer.deleted id is not a string"))
	}
	if err := ValidateCustomerID(id); err != nil {
		return "", rabbitmq.Permanent(err)
	}
	return id, nil
}

// Handler wraps a service's erase as a rabbitmq.ConsumerHandler for its queue
// q.<service>.customer.erasure. A malformed body is dead-lettered without retries (Permanent). An
// error from erase (a database failure, a broker failure) is returned as it is, so the consumer
// retries with backoff and dead-letters only when the retries run out: a failed erase is never
// acknowledged. nil acknowledges, which the consumer does only after erase returned, that is after
// its transaction committed.
func Handler(erase EraseFunc) rabbitmq.ConsumerHandler {
	return func(ctx context.Context, payload []byte) error {
		id, err := ParseDeleted(payload)
		if err != nil {
			return err
		}
		return erase(ctx, id)
	}
}
