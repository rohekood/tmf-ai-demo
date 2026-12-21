package rabbitmq

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// dynamicConsumerQueues lists queues whose names are not string literals at the
// NewConsumer call site (taken from config or passed through a wrapper func).
var dynamicConsumerQueues = []string{"q.pocv.saga", "q.bff.events"}

type rmqDefinitions struct {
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
	} `json:"bindings"`
}

// consumerQueuesInSource finds every string-literal queue name passed to
// NewConsumer / NewConsumerWithConnection (or the bff's newConsumerFunc wrapper)
// in non-test Go files under root.
func consumerQueuesInSource(t *testing.T, root string) []string {
	t.Helper()
	found := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() && (info.Name() == "node_modules" || info.Name() == ".git") {
			return filepath.SkipDir
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 3 {
				return true
			}
			var name string
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			case *ast.Ident:
				name = fn.Name
			}
			if name != "NewConsumer" && name != "NewConsumerWithConnection" && name != "newConsumerFunc" {
				return true
			}
			if lit, ok := call.Args[2].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if q, uerr := strconv.Unquote(lit.Value); uerr == nil {
					found[q] = true
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("scan services: %v", err)
	}
	out := make([]string, 0, len(found))
	for q := range found {
		out = append(out, q)
	}
	sort.Strings(out)
	return out
}

// TestDefinitionsMatchConsumerTopology guards against the consumer declaring a queue
// (non-passive, with x-dead-letter-exchange) that scripts/rabbitmq/definitions.json
// provisions differently, which makes RabbitMQ answer 406 PRECONDITION_FAILED.
func TestDefinitionsMatchConsumerTopology(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var defs rmqDefinitions
	if err := json.Unmarshal(raw, &defs); err != nil {
		t.Fatal(err)
	}
	queues := map[string]map[string]any{}
	durableQ := map[string]bool{}
	for _, q := range defs.Queues {
		queues[q.Name] = q.Arguments
		durableQ[q.Name] = q.Durable
	}
	exchanges := map[string]string{}
	durableX := map[string]bool{}
	for _, x := range defs.Exchanges {
		exchanges[x.Name] = x.Type
		durableX[x.Name] = x.Durable
	}
	bound := map[string]bool{}
	for _, b := range defs.Bindings {
		if b.DestinationType == "queue" {
			bound[b.Source+"->"+b.Destination] = true
		}
	}

	consumed := consumerQueuesInSource(t, filepath.Join("..", "..", "services"))
	if len(consumed) < 10 {
		t.Fatalf("source scan found only %d consumer queues (%v); scanner is broken", len(consumed), consumed)
	}
	consumed = append(consumed, dynamicConsumerQueues...)

	for _, q := range consumed {
		dlx, dlq := q+DeadLetterExchangeSuffix, q+DeadLetterQueueSuffix
		args, ok := queues[q]
		if !ok {
			t.Errorf("queue %q is consumed via NewConsumer but missing from definitions.json", q)
			continue
		}
		if !durableQ[q] || !durableQ[dlq] {
			t.Errorf("queue %q and %q must be durable", q, dlq)
		}
		if got, _ := args["x-dead-letter-exchange"].(string); got != dlx {
			t.Errorf("queue %q: x-dead-letter-exchange = %v, want %q", q, args["x-dead-letter-exchange"], dlx)
		}
		if len(args) != 1 {
			t.Errorf("queue %q: unexpected extra arguments %v (consumer declares only the DLX arg)", q, args)
		}
		if exchanges[dlx] != "fanout" || !durableX[dlx] {
			t.Errorf("exchange %q must be a durable fanout, got type %q durable %v", dlx, exchanges[dlx], durableX[dlx])
		}
		if _, ok := queues[dlq]; !ok {
			t.Errorf("dead-letter queue %q missing from definitions.json", dlq)
		}
		if !bound[dlx+"->"+dlq] {
			t.Errorf("binding %q -> %q missing from definitions.json", dlx, dlq)
		}
	}
}
