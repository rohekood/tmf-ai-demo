package topologytest

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
)

// fakeTB collects failures instead of failing the real test.
type fakeTB struct {
	errors []string
	fatal  bool
}

func (f *fakeTB) Helper() {}
func (f *fakeTB) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}
func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatal = true
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}

func (f *fakeTB) joined() string { return strings.Join(f.errors, "\n") }

const goodDefs = `{
 "exchanges": [{"name":"q.a.dlx","type":"fanout","durable":true}],
 "queues": [
  {"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}},
  {"name":"q.a.dlq","durable":true,"arguments":{}}
 ],
 "bindings": [
  {"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"},
  {"source":"ex","destination":"q.a","destination_type":"queue"},
  {"source":"ex","destination":"x","destination_type":"exchange"}
 ]
}`

func writeDefs(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "definitions.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRecorder_RecordsDistinctSortedQueues(t *testing.T) {
	var r Recorder
	c, err := r.NewConsumerWithConnection(nil, "ex", "q.b")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Subscribe("#", nil); err != nil || c.Close() != nil {
		t.Fatal("the recorded consumer must be a no-op")
	}
	r.Record("q.a")
	r.Record("q.b") // a supervisor rebuild records the same queue again
	if got := strings.Join(r.Queues(), ","); got != "q.a,q.b" {
		t.Errorf("Queues = %s", got)
	}
}

func TestRecorder_Await(t *testing.T) {
	var r Recorder
	if r.Await(1, 20*time.Millisecond) {
		t.Error("Await must time out with nothing recorded")
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		r.Record("q.a")
	}()
	if !r.Await(1, 5*time.Second) {
		t.Error("Await must see the queue recorded later")
	}
}

func TestAssertConsumesAt(t *testing.T) {
	path := writeDefs(t, goodDefs)
	var r Recorder
	r.Record("q.a")

	ok := &fakeTB{}
	assertConsumesAt(ok, path, &r, []string{"q.a", "q.a"})
	if len(ok.errors) != 0 {
		t.Errorf("matching consumption failed: %s", ok.joined())
	}

	extra := &fakeTB{}
	r.Record("q.new")
	assertConsumesAt(extra, path, &r, []string{"q.a"})
	if !strings.Contains(extra.joined(), "consumed queues = [q.a q.new], want [q.a]") || !strings.Contains(extra.joined(), `"q.new" is consumed via NewConsumer but missing`) {
		t.Errorf("an unregistered consumer must fail twice (expectation and definitions): %s", extra.joined())
	}

	dropped := &fakeTB{}
	var one Recorder
	one.Record("q.a")
	assertConsumesAt(dropped, path, &one, []string{"q.a", "q.gone"})
	if !strings.Contains(dropped.joined(), "want [q.a q.gone]") {
		t.Errorf("a consumer that was dropped must fail: %s", dropped.joined())
	}
}

func TestAssertDefinitionsAt_Violations(t *testing.T) {
	cases := []struct {
		name, defs, want string
	}{
		{"missing queue", `{}`, `"q.a" is consumed via NewConsumer but missing`},
		{"not durable", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":true}],"queues":[{"name":"q.a","durable":false,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}},{"name":"q.a.dlq","durable":true}],"bindings":[{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]}`, "must be durable"},
		{"dlq not durable", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":true}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}},{"name":"q.a.dlq","durable":false}],"bindings":[{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]}`, "must be durable"},
		{"wrong dlx", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":true}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"tmf.dlx"}},{"name":"q.a.dlq","durable":true}],"bindings":[{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]}`, "x-dead-letter-exchange = tmf.dlx"},
		{"extra args", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":true}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx","x-max-length":5}},{"name":"q.a.dlq","durable":true}],"bindings":[{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]}`, "but the consumer declares"},
		{"dlq extra args", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":true}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}},{"name":"q.a.dlq","durable":true,"arguments":{"x-max-length":5}}],"bindings":[{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]}`, `"q.a.dlq": arguments`},
		{"dlx not fanout", `{"exchanges":[{"name":"q.a.dlx","type":"topic","durable":true}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}},{"name":"q.a.dlq","durable":true}],"bindings":[{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]}`, "must be a durable fanout"},
		{"dlx not durable", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":false}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}},{"name":"q.a.dlq","durable":true}],"bindings":[{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]}`, "must be a durable fanout"},
		{"missing dlq", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":true}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}}]}`, `dead-letter queue "q.a.dlq" missing`},
		{"missing binding", `{"exchanges":[{"name":"q.a.dlx","type":"fanout","durable":true}],"queues":[{"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx"}},{"name":"q.a.dlq","durable":true}]}`, `binding "q.a.dlx" -> "q.a.dlq" missing`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tb := &fakeTB{}
			assertDefinitionsAt(tb, writeDefs(t, tc.defs), []string{"q.a"}, nil)
			if !strings.Contains(tb.joined(), tc.want) {
				t.Errorf("errors %q do not contain %q", tb.joined(), tc.want)
			}
		})
	}
}

func TestAssertDefinitionsAt_UnreadableDefinitionsAreFatal(t *testing.T) {
	missing := &fakeTB{}
	assertDefinitionsAt(missing, filepath.Join(t.TempDir(), "nope.json"), []string{"q.a"}, nil)
	if !missing.fatal {
		t.Error("a missing definitions file must be fatal")
	}
	bad := &fakeTB{}
	assertDefinitionsAt(bad, writeDefs(t, "{"), []string{"q.a"}, nil)
	if !bad.fatal || !strings.Contains(bad.joined(), "parse") {
		t.Errorf("malformed definitions must be fatal: %s", bad.joined())
	}
}

// The exported entry points read the repository's real definitions.json.
func TestAssertDefinitions_RealFile(t *testing.T) {
	AssertDefinitions(t, "q.bff.events", "q.mock.billing")
	var r Recorder
	r.Record("q.pocv.rpc")
	AssertConsumes(t, &r, "q.pocv.rpc")

	bad := &fakeTB{}
	AssertDefinitions(bad, "q.not.defined")
	if len(bad.errors) == 0 {
		t.Error("an undefined queue must fail against the real definitions")
	}
}

const routeDefs = `{
 "bindings": [
  {"source":"a","destination":"q.exact","destination_type":"queue","routing_key":"evt.x.created"},
  {"source":"a","destination":"q.star","destination_type":"queue","routing_key":"evt.*.created"},
  {"source":"a","destination":"q.hash","destination_type":"queue","routing_key":"evt.#"},
  {"source":"a","destination":"q.all","destination_type":"queue","routing_key":"#"},
  {"source":"a","destination":"q.other","destination_type":"queue","routing_key":"evt.x.deleted"},
  {"source":"a","destination":"q.short","destination_type":"queue","routing_key":"evt"},
  {"source":"a","destination":"b","destination_type":"exchange","routing_key":"evt.x.#"},
  {"source":"b","destination":"a","destination_type":"exchange","routing_key":"#"},
  {"source":"b","destination":"q.viab","destination_type":"queue","routing_key":"evt.x.created"},
  {"source":"c","destination":"q.c","destination_type":"queue","routing_key":"evt.x.created"},
  {"source":"c","destination":"q.tail","destination_type":"queue","routing_key":"#.created"}
 ]
}`

func TestRoutesAt_FollowsTopicsAndExchangeBindings(t *testing.T) {
	path := writeDefs(t, routeDefs)
	tb := &fakeTB{}
	got := routesAt(tb, path, "a", "evt.x.created")
	want := []string{"q.all", "q.exact", "q.hash", "q.star", "q.viab"}
	if strings.Join(got, ",") != strings.Join(want, ",") || len(tb.errors) != 0 {
		t.Errorf("routes = %v, want %v (errors %v)", got, want, tb.errors)
	}
	if got := routesAt(tb, path, "c", "evt.x.deleted"); len(got) != 0 { // "#.created" must not match a key ending in .deleted
		t.Errorf("routes from c = %v, want none", got)
	}
	if got := routesAt(tb, path, "a", "evt.x"); strings.Join(got, ",") != "q.all,q.hash" {
		t.Errorf("a short key must match # and evt.# only, got %v", got)
	}
}

func TestRoutesAt_UnreadableDefinitionsAreFatal(t *testing.T) {
	bad := &fakeTB{}
	if got := routesAt(bad, writeDefs(t, "{"), "a", "k"); got != nil || !bad.fatal {
		t.Errorf("malformed definitions must be fatal, got %v", got)
	}
}

// Routes reads the repository's real definitions.json.
func TestRoutes_RealFile(t *testing.T) {
	got := Routes(t, "tmf.events", "evt.party.deletion_initiated")
	if !slices.Contains(got, "customer.events") {
		t.Errorf("routes = %v, want customer.events among them", got)
	}
}

const ttlDefs = `{
 "exchanges": [{"name":"q.a.dlx","type":"fanout","durable":true}],
 "queues": [
  {"name":"q.a","durable":true,"arguments":{"x-dead-letter-exchange":"q.a.dlx","x-message-ttl":15000}},
  {"name":"q.a.dlq","durable":true,"arguments":{"x-max-length":1000}}
 ],
 "bindings": [{"source":"q.a.dlx","destination":"q.a.dlq","destination_type":"queue"}]
}`

func TestAssertConsumesAt_ComparesTheArgumentsTheOptionsDeclare(t *testing.T) {
	path := writeDefs(t, ttlDefs)
	withOpts := func() *Recorder {
		var r Recorder
		r.Record("q.a", rabbitmq.WithQueueMessageTTL(15*time.Second), rabbitmq.WithDeadLetterQueueMaxLength(1000))
		return &r
	}

	ok := &fakeTB{}
	assertConsumesAt(ok, path, withOpts(), []string{"q.a"})
	if len(ok.errors) != 0 {
		t.Errorf("definitions matching the options failed: %s", ok.joined())
	}

	// Through the constructor seam signature too.
	var viaSeam Recorder
	if _, err := viaSeam.NewConsumerWithConnection(nil, "ex", "q.a", rabbitmq.WithQueueMessageTTL(15*time.Second), rabbitmq.WithDeadLetterQueueMaxLength(1000)); err != nil {
		t.Fatal(err)
	}
	seam := &fakeTB{}
	assertConsumesAt(seam, path, &viaSeam, []string{"q.a"})
	if len(seam.errors) != 0 {
		t.Errorf("options given to the seam were not recorded: %s", seam.joined())
	}

	// The definitions carry a TTL the consumer does not declare: 406 at start.
	var bare Recorder
	bare.Record("q.a")
	drift := &fakeTB{}
	assertConsumesAt(drift, path, &bare, []string{"q.a"})
	if !strings.Contains(drift.joined(), `queue "q.a": arguments`) || !strings.Contains(drift.joined(), `"q.a.dlq": arguments`) {
		t.Errorf("a consumer without the options must fail against definitions that carry the arguments: %s", drift.joined())
	}

	// The consumer declares another TTL than the definitions hold.
	var other Recorder
	other.Record("q.a", rabbitmq.WithQueueMessageTTL(time.Second), rabbitmq.WithDeadLetterQueueMaxLength(1000))
	wrong := &fakeTB{}
	assertConsumesAt(wrong, path, &other, []string{"q.a"})
	if !strings.Contains(wrong.joined(), `queue "q.a": arguments`) {
		t.Errorf("a different TTL must fail: %s", wrong.joined())
	}
}
