package rabbitmq

import (
	"time"

	"tmf/pkg/erasure"
)

// testOutboxRetention is the outbox retention the repository of the tests scrubs up to.
const testOutboxRetention = 7 * 24 * time.Hour

// testKeys are the erasure keys of the tests: the public development key (APP_ENV=test).
var testKeys = func() *erasure.Keys {
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return keys
}()
