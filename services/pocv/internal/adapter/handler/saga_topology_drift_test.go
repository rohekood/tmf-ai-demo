package handler_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The saga tests rely on the Consumer declaring q.pocv.saga and q.pocv.saga.dlx/.dlq itself.
// Production topology comes from scripts/rabbitmq/definitions.json, so the topology the Consumer
// declares at runtime is compared with that file: a drift between the two fails the test.

const definitionsPath = "../../../../../scripts/rabbitmq/definitions.json"

type mqExchange struct {
	Name       string         `json:"name"`
	Type       string         `json:"type"`
	Durable    bool           `json:"durable"`
	AutoDelete bool           `json:"auto_delete"`
	Internal   bool           `json:"internal"`
	Arguments  map[string]any `json:"arguments"`
}

type mqQueue struct {
	Name       string         `json:"name"`
	Durable    bool           `json:"durable"`
	AutoDelete bool           `json:"auto_delete"`
	Arguments  map[string]any `json:"arguments"`
}

type mqBinding struct {
	Source      string         `json:"source"`
	Destination string         `json:"destination"`
	Type        string         `json:"destination_type"`
	RoutingKey  string         `json:"routing_key"`
	Arguments   map[string]any `json:"arguments"`
}

// topology is the part of a broker's definitions this check covers.
type topology struct {
	Exchanges []mqExchange `json:"exchanges"`
	Queues    []mqQueue    `json:"queues"`
	Bindings  []mqBinding  `json:"bindings"`
}

func normArgs(a map[string]any) map[string]any {
	if a == nil {
		return map[string]any{}
	}
	return a
}

// sagaTopologyDiff compares the saga exchanges, queues and bindings of two topologies and returns
// one line per difference (none: they match). Exchange, queue and binding sets are each compared
// in full: type, durability, every argument, routing key.
func sagaTopologyDiff(want, got topology) []string {
	var diffs []string
	isSaga := func(n string) bool {
		return n == sagaExchange || n == sagaQueue || n == sagaDLQ || n == sagaQueue+".dlx"
	}
	ex := func(t topology) map[string]mqExchange {
		m := map[string]mqExchange{}
		for _, e := range t.Exchanges {
			if isSaga(e.Name) {
				e.Arguments = normArgs(e.Arguments)
				m[e.Name] = e
			}
		}
		return m
	}
	q := func(t topology) map[string]mqQueue {
		m := map[string]mqQueue{}
		for _, e := range t.Queues {
			if isSaga(e.Name) {
				e.Arguments = normArgs(e.Arguments)
				m[e.Name] = e
			}
		}
		return m
	}
	b := func(t topology) map[string]mqBinding {
		m := map[string]mqBinding{}
		for _, e := range t.Bindings {
			if e.Type == "queue" && isSaga(e.Destination) {
				e.Arguments = normArgs(e.Arguments)
				m[fmt.Sprintf("%s -> %s [%s]", e.Source, e.Destination, e.RoutingKey)] = e
			}
		}
		return m
	}
	diffMaps := func(kind string, w, g any) {
		wv, gv := reflect.ValueOf(w), reflect.ValueOf(g)
		for _, k := range wv.MapKeys() {
			gk := gv.MapIndex(k)
			if !gk.IsValid() {
				diffs = append(diffs, fmt.Sprintf("%s %v is in definitions.json but not declared", kind, k))
			} else if !reflect.DeepEqual(wv.MapIndex(k).Interface(), gk.Interface()) {
				diffs = append(diffs, fmt.Sprintf("%s %v differs: definitions.json %+v, declared %+v",
					kind, k, wv.MapIndex(k).Interface(), gk.Interface()))
			}
		}
		for _, k := range gv.MapKeys() {
			if !wv.MapIndex(k).IsValid() {
				diffs = append(diffs, fmt.Sprintf("%s %v is declared but not in definitions.json", kind, k))
			}
		}
	}
	diffMaps("exchange", ex(want), ex(got))
	diffMaps("queue", q(want), q(got))
	diffMaps("binding", b(want), b(got))
	return diffs
}

func loadDefinitions(t *testing.T, path string) topology {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var d topology
	require.NoError(t, json.Unmarshal(raw, &d))
	return d
}

// declaredTopology reads the saga topology back from the broker's management API.
func (e *sagaEnv) declaredTopology(t *testing.T) topology {
	t.Helper()
	get := func(path string, out any) {
		resp := mgmtDo(t, e.mgmtURL, http.MethodGet, path, "")
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
	}
	vh := url.PathEscape(e.vhost)
	var got topology
	for _, n := range []string{sagaExchange, sagaQueue + ".dlx"} {
		var x mqExchange
		get("/api/exchanges/"+vh+"/"+n, &x)
		got.Exchanges = append(got.Exchanges, x)
	}
	for _, n := range []string{sagaQueue, sagaDLQ} {
		var x mqQueue
		get("/api/queues/"+vh+"/"+n, &x)
		got.Queues = append(got.Queues, x)
		var bs []mqBinding
		get("/api/queues/"+vh+"/"+n+"/bindings", &bs)
		for _, b := range bs {
			if b.Source != "" { // the implicit default-exchange binding
				got.Bindings = append(got.Bindings, b)
			}
		}
	}
	return got
}

func TestSagaTopology_MatchesDefinitionsJSON(t *testing.T) {
	defer terminateOnPanic()
	env := startSagaEnv(t, 0, 0, 3)
	want := loadDefinitions(t, definitionsPath)
	got := env.declaredTopology(t)

	// Spot-check that the comparison sees the facts it exists for, so an empty match is not a pass.
	var sawDLX, sawHash bool
	for _, q := range got.Queues {
		sawDLX = sawDLX || (q.Name == sagaQueue && q.Arguments["x-dead-letter-exchange"] == sagaQueue+".dlx")
	}
	for _, b := range got.Bindings {
		sawHash = sawHash || (b.Source == sagaExchange && b.Destination == sagaQueue && b.RoutingKey == sagaBindingKey)
	}
	assert.True(t, sawDLX, "x-dead-letter-exchange is declared")
	assert.True(t, sawHash, "the # binding is declared")

	assert.Empty(t, sagaTopologyDiff(want, got), "declared topology drifted from scripts/rabbitmq/definitions.json")
}

// The comparison must notice a changed value in definitions.json: mutate a scratch copy of the
// file (never the original) and require a difference for each mutation.
func TestSagaTopologyDiff_DetectsDrift(t *testing.T) {
	base := loadDefinitions(t, definitionsPath)
	require.Empty(t, sagaTopologyDiff(base, base))

	mutate := func(t *testing.T, edit func(string) string) topology {
		t.Helper()
		raw, err := os.ReadFile(definitionsPath)
		require.NoError(t, err)
		scratch := filepath.Join(t.TempDir(), "definitions.json")
		out := edit(string(raw))
		require.NotEqual(t, string(raw), out, "the mutation changed the copy")
		require.NoError(t, os.WriteFile(scratch, []byte(out), 0o600))
		return loadDefinitions(t, scratch)
	}
	cases := map[string]func(string) string{
		"dead-letter exchange": func(s string) string {
			return strings.Replace(s, `"x-dead-letter-exchange": "q.pocv.saga.dlx"`, `"x-dead-letter-exchange": "q.pocv.saga.other"`, 1)
		},
		"extra queue argument": func(s string) string {
			return strings.Replace(s, `"x-dead-letter-exchange": "q.pocv.saga.dlx"`, `"x-dead-letter-exchange": "q.pocv.saga.dlx", "x-message-ttl": 1000`, 1)
		},
		"dlx type": func(s string) string {
			i := strings.Index(s, `"name": "q.pocv.saga.dlx"`)
			return s[:i] + strings.Replace(s[i:], `"fanout"`, `"direct"`, 1)
		},
		"hash binding": func(s string) string {
			i := strings.Index(s, `"destination": "q.pocv.saga"`)
			return s[:i] + strings.Replace(s[i:], `"routing_key": "#"`, `"routing_key": "evt.#"`, 1)
		},
		"dlq binding key": func(s string) string {
			i := strings.Index(s, `"destination": "q.pocv.saga.dlq"`)
			return s[:i] + strings.Replace(s[i:], `"routing_key": ""`, `"routing_key": "x"`, 1)
		},
		"dlq durability": func(s string) string {
			i := strings.Index(s, `"name": "q.pocv.saga.dlq"`)
			return s[:i] + strings.Replace(s[i:], `"durable": true`, `"durable": false`, 1)
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			assert.NotEmpty(t, sagaTopologyDiff(mutate(t, edit), base))
		})
	}
}
