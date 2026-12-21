package rabbitmq

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// dynamicConsumerCalls allowlists the consumer calls whose queue argument is not
// a string literal (taken from config or passed through a wrapper func). The key
// is "<path relative to services/>|<queue argument expression>"; the value lists
// the queue names that call can resolve to, which the topology check then covers.
// A non-literal call missing here fails the guard, and so does an entry no call
// matches any more, so the list cannot silently go stale.
var dynamicConsumerCalls = map[string][]string{
	"pocv/internal/app/app.go|cfg.QueueName": {"q.pocv.saga"},
	"demo-ui/bff/cmd/server/main.go|queue":   {"q.bff.events"},
}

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
// in non-test Go files under root. Calls whose queue argument is not a literal
// are returned as "<relative path>|<expression>" keys in dynamic.
func consumerQueuesInSource(t *testing.T, root string) (literals, dynamic []string) {
	t.Helper()
	found := map[string]bool{}
	dyn := map[string]bool{}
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
				return true
			}
			rel, _ := filepath.Rel(root, path)
			dyn[filepath.ToSlash(rel)+"|"+types.ExprString(call.Args[2])] = true
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("scan services: %v", err)
	}
	for q := range found {
		literals = append(literals, q)
	}
	for d := range dyn {
		dynamic = append(dynamic, d)
	}
	sort.Strings(literals)
	sort.Strings(dynamic)
	return literals, dynamic
}

// resolveDynamicCalls maps the dynamic call sites found in source to queue names
// via the allowlist, and reports every call site that is not allowlisted and
// every allowlist entry that matches no call site.
func resolveDynamicCalls(found []string, allow map[string][]string) (queues, problems []string) {
	seen := map[string]bool{}
	for _, site := range found {
		seen[site] = true
		names, ok := allow[site]
		if !ok {
			problems = append(problems, "consumer call "+site+" has a non-literal queue argument; use a string literal or add it to dynamicConsumerCalls")
			continue
		}
		queues = append(queues, names...)
	}
	for site := range allow {
		if !seen[site] {
			problems = append(problems, "dynamicConsumerCalls entry "+site+" matches no consumer call; remove it")
		}
	}
	sort.Strings(problems)
	return queues, problems
}

func TestResolveDynamicCalls(t *testing.T) {
	allow := map[string][]string{"a.go|cfg.Q": {"q.a"}, "gone.go|x": {"q.gone"}}
	queues, problems := resolveDynamicCalls([]string{"a.go|cfg.Q", "new.go|name"}, allow)
	if len(queues) != 1 || queues[0] != "q.a" {
		t.Errorf("queues = %v, want [q.a]", queues)
	}
	if len(problems) != 2 || !strings.Contains(problems[0], "new.go|name") || !strings.Contains(problems[1], "gone.go|x") {
		t.Errorf("problems = %v, want stale gone.go and unlisted new.go", problems)
	}
	if q, p := resolveDynamicCalls([]string{"a.go|cfg.Q"}, map[string][]string{"a.go|cfg.Q": {"q.a"}}); len(q) != 1 || len(p) != 0 {
		t.Errorf("clean case: queues %v problems %v", q, p)
	}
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

	consumed, dynamic := consumerQueuesInSource(t, filepath.Join("..", "..", "services"))
	if len(consumed) < 10 {
		t.Fatalf("source scan found only %d consumer queues (%v); scanner is broken", len(consumed), consumed)
	}
	dynQueues, problems := resolveDynamicCalls(dynamic, dynamicConsumerCalls)
	for _, p := range problems {
		t.Error(p)
	}
	consumed = append(consumed, dynQueues...)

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
