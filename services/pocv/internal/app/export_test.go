package app

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/dbpool"
	"tmf/pkg/health"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/worker"
)

// SetConstructors swaps the RabbitMQ constructors for the duration of a test
// and returns a restore func.
func SetConstructors(
	rpc func(string, ...rabbitmq.RPCClientOption) (*rabbitmq.RPCClient, error),
	consumer func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error),
) (restore func()) {
	oldRPC, oldConsumer := newRPCClient, newConsumer
	if rpc != nil {
		newRPCClient = rpc
	}
	if consumer != nil {
		newConsumer = consumer
	}
	return func() { newRPCClient, newConsumer = oldRPC, oldConsumer }
}

// SetDialRabbit swaps the dialer of the consumers' connection and returns a restore func.
func SetDialRabbit(dial func(string) (*amqp.Connection, error)) (restore func()) {
	old := dialRabbit
	dialRabbit = dial
	return func() { dialRabbit = old }
}

// SetRabbitRetryDelay shortens the pause before the consumers' connection is re-established
// and returns a restore func.
func SetRabbitRetryDelay(d time.Duration) (restore func()) {
	old := rabbitRetryDelay
	rabbitRetryDelay = d
	return func() { rabbitRetryDelay = old }
}

// ConnectionNames are the names the service gives its broker connections.
func ConnectionNames() []string {
	return []string{connectionName, publisherConnectionName, rpcConnectionName}
}

// OpenDB exposes openDB to the tests.
var OpenDB = openDB

// SetApplyPool swaps the function that applies the pool limits and returns a restore func.
func SetApplyPool(apply func(*sql.DB, dbpool.Config)) (restore func()) {
	old := applyPool
	applyPool = apply
	return func() { applyPool = old }
}

// SetRunOutbox swaps the function that runs the outbox worker and returns a restore func.
func SetRunOutbox(run func(context.Context, *worker.OutboxWorker)) (restore func()) {
	old := runOutbox
	runOutbox = run
	return func() { runOutbox = old }
}

// SetListenProbes exposes the probe server's binder, so a test can wrap it and read the port the
// kernel assigned; it returns a restore func.
func SetListenProbes(wrap func(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error)) (restore func()) {
	old := listenProbes
	listenProbes = wrap(old)
	return func() { listenProbes = old }
}

// SetRunOutboxPruner swaps the function that runs the outbox pruner and returns a restore func.
func SetRunOutboxPruner(run func(context.Context, *outbox.Pruner)) (restore func()) {
	old := runOutboxPruner
	runOutboxPruner = run
	return func() { runOutboxPruner = old }
}

// SetOutboxPruneInterval shortens how often the outbox pruner looks and returns a restore func.
func SetOutboxPruneInterval(d time.Duration) (restore func()) {
	old := outboxPruneInterval
	outboxPruneInterval = d
	return func() { outboxPruneInterval = old }
}
