package main

import (
	"fmt"
	"strings"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/envconfig"
	kit "tmf/pkg/erasure"
	"tmf/pkg/erasure/s3journal"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/privacy"
)

// Environment of the erasure feature (docs/PRODUCTION_SECRETS.md, docs/architecture/PERSONAL_DATA.md):
// the keys and the journal credentials are read by the kit (erasure.LoadKeys, s3journal.ConfigFromEnv).
const (
	envExpectedServices = "ERASURE_EXPECTED_SERVICES"
	envRetryInterval    = "ERASURE_RETRY_INTERVAL"
	envLedgerRetention  = "ERASURE_LEDGER_RETENTION"
)

// erasureSettings is the erasure configuration read at start-up.
type erasureSettings struct {
	keys          *kit.Keys
	journal       privacy.Journal
	expected      []string
	retryInterval time.Duration
	// ledgerRetention is how long a completed or voided request is kept; zero means not set (kept).
	ledgerRetention time.Duration
}

// ledgerPruneInterval is how often the ledger pruner runs.
const ledgerPruneInterval = 24 * time.Hour

// loadErasureSettings fails closed: without the keys (outside an allowlisted APP_ENV), the journal
// credentials or the list of services whose confirmation completes a request, the service does not
// start, because a delete that skipped the journal or could never be seen complete would break the
// erasure contract. ERASURE_JOURNAL_* is the append-only credential; the replay command holds the
// read-only one.
func loadErasureSettings(getEnvFn func(string, string) string) (erasureSettings, error) {
	getenv := func(k string) string { return getEnvFn(k, "") }
	keys, err := kit.LoadKeys(getenv)
	if err != nil {
		return erasureSettings{}, err
	}
	expected := splitServices(getenv(envExpectedServices))
	if len(expected) == 0 {
		return erasureSettings{}, fmt.Errorf("%s is required: the services whose erasure confirmation completes a request, comma-separated", envExpectedServices)
	}
	cfg, err := s3journal.ConfigFromEnv(getenv)
	if err != nil {
		return erasureSettings{}, err
	}
	store, err := s3journal.New(cfg)
	if err != nil {
		return erasureSettings{}, err
	}
	interval, err := envconfig.PositiveDuration(envRetryInterval, getenv(envRetryInterval), privacy.DefaultRetryInterval, "30s")
	if err != nil {
		return erasureSettings{}, err
	}
	retention, err := envconfig.NonNegativeDuration(envLedgerRetention, getenv(envLedgerRetention), 0, "2880h")
	if err != nil {
		return erasureSettings{}, err
	}
	if retention > 0 && retention < privacy.MinLedgerRetention {
		return erasureSettings{}, fmt.Errorf("%s %s is under the floor of %s (PERSONAL_DATA.md 4.5): at least the backup retention plus 30 days, never under 90 days", envLedgerRetention, retention, privacy.MinLedgerRetention)
	}
	return erasureSettings{keys: keys, journal: kit.NewWriter(keys, store), expected: expected, retryInterval: interval, ledgerRetention: retention}, nil
}

// splitServices parses a comma-separated list, trimming blanks and dropping empty and repeated entries.
func splitServices(v string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// newConfirmationConsumer builds the consumer of the erasure confirmations on the supervised
// connection: the queue is owned by this service (scripts/rabbitmq/definitions.json) and bound to
// privacy.events with evt.privacy.customer.erased.
var newConfirmationConsumer = func(conn *amqp.Connection, handler rabbitmq.ConsumerHandler) (rabbitmq.Consumer, error) {
	c, err := newConsumerFunc(conn, kit.ConfirmationExchange, kit.ConfirmationQueue, rabbitmq.WithMessageTimeout(30*time.Second))
	if err != nil {
		return nil, err
	}
	if err := c.Subscribe(kit.ConfirmationRoutingKey, handler); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}
