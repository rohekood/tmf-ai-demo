// Package topologytest checks, from a service's own tests, that the queues the service consumes
// through pkg/rabbitmq match scripts/rabbitmq/definitions.json.
//
// A consumer declared with the dead-letter topology (queue "q.x" with argument
// x-dead-letter-exchange "q.x.dlx", fanout exchange "q.x.dlx", queue "q.x.dlq" bound to it) makes
// RabbitMQ answer 406 PRECONDITION_FAILED when the broker was provisioned differently, so the
// definitions must follow the call sites.
//
// The service's test swaps the constructor seam it already has (newConsumerFunc and the like) for
// Recorder.NewConsumerWithConnection and runs the service's real setup. Whatever the setup
// consumes is recorded from the real call, so there is no second list that could drift from the
// call sites: AssertConsumes compares the recorded queues with the queues the test expects (a
// consumer added or dropped without updating the test fails it) and checks each against the
// definitions (a queue missing from definitions.json, a wrong dead-letter argument or a
// non-durable queue fails it). Call sites are free to use helpers, constants or config.
package topologytest

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/rabbitmq"
)

// TB is the subset of testing.TB the assertions use; *testing.T satisfies it.
type TB interface {
	Helper()
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// Recorder records every consumer a service constructs.
type Recorder struct {
	mu     sync.Mutex
	queues []string
	opts   map[string][]rabbitmq.ConsumerOption
}

// NewConsumerWithConnection has the signature of rabbitmq.NewConsumerWithConnection. It records
// the queue and returns a consumer whose Subscribe and Close succeed, so the service's setup runs
// to the end without a broker.
func (r *Recorder) NewConsumerWithConnection(_ *amqp.Connection, _, queue string, opts ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
	return r.Record(queue, opts...), nil
}

// Record notes that queue is consumed and returns the no-op consumer. Use it from a constructor
// seam whose signature differs from rabbitmq.NewConsumerWithConnection. The options are kept: the
// arguments they make the consumer declare (rabbitmq.QueueArguments) must be the ones in
// definitions.json.
func (r *Recorder) Record(queue string, opts ...rabbitmq.ConsumerOption) rabbitmq.Consumer {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queues = append(r.queues, queue)
	if r.opts == nil {
		r.opts = map[string][]rabbitmq.ConsumerOption{}
	}
	r.opts[queue] = opts
	return noopConsumer{}
}

// Queues returns the distinct queues recorded so far, sorted. A supervisor that rebuilds its
// consumers after a reconnect records the same queues again; they count once.
func (r *Recorder) Queues() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.queues)
	sort.Strings(out)
	return slices.Compact(out)
}

// Await waits until n distinct queues are recorded or d passes, and reports whether they are.
func (r *Recorder) Await(n int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if len(r.Queues()) >= n {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type noopConsumer struct{}

func (noopConsumer) Subscribe(string, rabbitmq.ConsumerHandler) error { return nil }
func (noopConsumer) Close() error                                     { return nil }

// definitionsPath is scripts/rabbitmq/definitions.json, found from this source file so it does not
// depend on the working directory of the calling test.
func definitionsPath() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "scripts", "rabbitmq", "definitions.json")
}

// AssertConsumes fails t unless the recorder saw exactly the queues in want, and every one of
// them is provisioned correctly in scripts/rabbitmq/definitions.json.
func AssertConsumes(t TB, r *Recorder, want ...string) {
	t.Helper()
	assertConsumesAt(t, definitionsPath(), r, want)
}

func assertConsumesAt(t TB, path string, r *Recorder, want []string) {
	t.Helper()
	got := r.Queues()
	want = slices.Compact(sorted(want))
	if !slices.Equal(got, want) {
		t.Errorf("consumed queues = %v, want %v: update the test's expectation (and definitions.json) when a service starts or stops consuming a queue", got, want)
	}
	assertDefinitionsAt(t, path, got, r.options())
}

func (r *Recorder) options() map[string][]rabbitmq.ConsumerOption {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.opts)
}

// AssertDefinitions fails t unless every queue in queues is provisioned correctly in
// scripts/rabbitmq/definitions.json.
func AssertDefinitions(t TB, queues ...string) {
	t.Helper()
	assertDefinitionsAt(t, definitionsPath(), queues, nil)
}

type definitions struct {
	Exchanges []struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		Durable bool   `json:"durable"`
	} `json:"exchanges"`
	Queues []struct {
		Name      string         `json:"name"`
		Durable   bool           `json:"durable"`
		Arguments map[string]any `json:"arguments"`
	} `json:"queues"`
	Bindings []struct {
		Source          string `json:"source"`
		Destination     string `json:"destination"`
		DestinationType string `json:"destination_type"`
		RoutingKey      string `json:"routing_key"`
	} `json:"bindings"`
}

func load(path string) (*definitions, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var defs definitions
	if err := json.Unmarshal(raw, &defs); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &defs, nil
}

// sameArgs compares broker arguments as JSON sees them (numbers are float64 in definitions.json).
func sameArgs(got map[string]any, want amqp.Table) bool {
	raw, _ := json.Marshal(want)
	var w map[string]any
	_ = json.Unmarshal(raw, &w)
	if len(got) == 0 && len(w) == 0 {
		return true
	}
	return reflect.DeepEqual(got, w)
}

func assertDefinitionsAt(t TB, path string, queues []string, opts map[string][]rabbitmq.ConsumerOption) {
	t.Helper()
	defs, err := load(path)
	if err != nil {
		t.Fatalf("%v", err)
		return
	}
	args := map[string]map[string]any{}
	durableQ := map[string]bool{}
	for _, q := range defs.Queues {
		args[q.Name] = q.Arguments
		durableQ[q.Name] = q.Durable
	}
	exType := map[string]string{}
	durableX := map[string]bool{}
	for _, x := range defs.Exchanges {
		exType[x.Name] = x.Type
		durableX[x.Name] = x.Durable
	}
	bound := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.DestinationType == "queue" {
			bound[b.Source+"->"+b.Destination] = true
		}
	}
	for _, q := range queues {
		dlx, dlq := q+rabbitmq.DeadLetterExchangeSuffix, q+rabbitmq.DeadLetterQueueSuffix
		qargs, ok := args[q]
		if !ok {
			t.Errorf("queue %q is consumed via NewConsumer but missing from definitions.json", q)
			continue
		}
		if !durableQ[q] || !durableQ[dlq] {
			t.Errorf("queue %q and %q must be durable", q, dlq)
		}
		if got, _ := qargs["x-dead-letter-exchange"].(string); got != dlx {
			t.Errorf("queue %q: x-dead-letter-exchange = %v, want %q", q, qargs["x-dead-letter-exchange"], dlx)
		}
		wantQ, wantDLQ := rabbitmq.QueueArguments(q, opts[q]...)
		if !sameArgs(qargs, wantQ) {
			t.Errorf("queue %q: arguments %v, but the consumer declares %v (RabbitMQ answers 406 on a mismatch)", q, qargs, wantQ)
		}
		if !sameArgs(args[dlq], wantDLQ) {
			t.Errorf("queue %q: arguments %v, but the consumer declares %v (RabbitMQ answers 406 on a mismatch)", dlq, args[dlq], wantDLQ)
		}
		if exType[dlx] != "fanout" || !durableX[dlx] {
			t.Errorf("exchange %q must be a durable fanout, got type %q durable %v", dlx, exType[dlx], durableX[dlx])
		}
		if _, ok := args[dlq]; !ok {
			t.Errorf("dead-letter queue %q missing from definitions.json", dlq)
		}
		if !bound[dlx+"->"+dlq] {
			t.Errorf("binding %q -> %q missing from definitions.json", dlx, dlq)
		}
	}
}

// Routes returns the queues a message published to exchange with routing key reaches in
// scripts/rabbitmq/definitions.json, sorted: bindings to queues, and exchange-to-exchange bindings
// followed transitively, with the topic matching RabbitMQ applies ("*" one word, "#" zero or more).
// It treats every exchange as a topic exchange, which holds for the event exchanges tests ask about.
func Routes(t TB, exchange, key string) []string {
	t.Helper()
	return routesAt(t, definitionsPath(), exchange, key)
}

func routesAt(t TB, path, exchange, key string) []string {
	t.Helper()
	defs, err := load(path)
	if err != nil {
		t.Fatalf("%v", err)
		return nil
	}
	reached := map[string]bool{}
	seen := map[string]bool{}
	var walk func(ex string)
	walk = func(ex string) {
		if seen[ex] {
			return
		}
		seen[ex] = true
		for _, b := range defs.Bindings {
			if b.Source != ex || !topicMatch(strings.Split(b.RoutingKey, "."), strings.Split(key, ".")) {
				continue
			}
			if b.DestinationType == "exchange" {
				walk(b.Destination)
			} else {
				reached[b.Destination] = true
			}
		}
	}
	walk(exchange)
	out := make([]string, 0, len(reached))
	for q := range reached {
		out = append(out, q)
	}
	sort.Strings(out)
	return out
}

// topicMatch reports whether the dot-separated routing key words match the binding pattern words.
func topicMatch(pattern, words []string) bool {
	if len(pattern) == 0 {
		return len(words) == 0
	}
	switch pattern[0] {
	case "#":
		for i := 0; i <= len(words); i++ {
			if topicMatch(pattern[1:], words[i:]) {
				return true
			}
		}
		return false
	case "*":
		return len(words) > 0 && topicMatch(pattern[1:], words[1:])
	}
	return len(words) > 0 && words[0] == pattern[0] && topicMatch(pattern[1:], words[1:])
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	sort.Strings(out)
	return out
}
