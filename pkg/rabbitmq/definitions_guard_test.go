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

// rabbitmqImportSuffix identifies the shared rabbitmq package among a file's imports.
const rabbitmqImportSuffix = "pkg/rabbitmq"

// consumerFuncNames are the callee names always treated as consumer calls: the
// constructors themselves and the newConsumerFunc wrapper some services use.
var consumerFuncNames = map[string]bool{
	"NewConsumer":               true,
	"NewConsumerWithConnection": true,
	"newConsumerFunc":           true,
}

// rabbitmqImportNames returns the local names under which f imports the shared
// rabbitmq package (its package name, or an explicit alias).
func rabbitmqImportNames(f *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || (p != rabbitmqImportSuffix && !strings.HasSuffix(p, "/"+rabbitmqImportSuffix)) {
			continue
		}
		if imp.Name != nil {
			names[imp.Name.Name] = true
		} else {
			names["rabbitmq"] = true
		}
	}
	return names
}

// consumerSeams returns the names of package-level vars in f initialised with
// rabbitmq.NewConsumer or rabbitmq.NewConsumerWithConnection (a test seam such as
// `newConsumer = rabbitmq.NewConsumer`). Calls through such a var are consumer calls.
func consumerSeams(f *ast.File) []string {
	imports := rabbitmqImportNames(f)
	var seams []string
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Values) != len(vs.Names) {
				continue
			}
			for i, v := range vs.Values {
				sel, ok := v.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "NewConsumer" && sel.Sel.Name != "NewConsumerWithConnection") {
					continue
				}
				if x, ok := sel.X.(*ast.Ident); ok && imports[x.Name] {
					seams = append(seams, vs.Names[i].Name)
				}
			}
		}
	}
	return seams
}

// consumerQueuesInSource finds every string-literal queue name passed to a
// consumer constructor in non-test Go files under root: NewConsumer,
// NewConsumerWithConnection, the newConsumerFunc wrapper, or any package-level
// var aliasing rabbitmq.NewConsumer(WithConnection) in the same package.
// Calls whose queue argument is not a literal are returned as
// "<relative path>|<expression>" keys in dynamic.
func consumerQueuesInSource(t *testing.T, root string) (literals, dynamic []string) {
	t.Helper()
	found := map[string]bool{}
	dyn := map[string]bool{}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	seamsByDir := map[string]map[string]bool{}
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
		files[path] = f
		dir := filepath.Dir(path)
		for _, name := range consumerSeams(f) {
			if seamsByDir[dir] == nil {
				seamsByDir[dir] = map[string]bool{}
			}
			seamsByDir[dir][name] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan services: %v", err)
	}
	for path, f := range files {
		seams := seamsByDir[filepath.Dir(path)]
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 3 {
				return true
			}
			var name string
			isSeam := false
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			case *ast.Ident:
				name = fn.Name
				isSeam = seams[name]
			}
			if !consumerFuncNames[name] && !isSeam {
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

// TestConsumerScannerDetectsSeams proves the scanner follows an aliased consumer
// constructor (package-level var, possibly under an import alias, declared in a
// different file of the package), keeps the literal names, and ignores vars and
// functions that are not consumer constructors.
func TestConsumerScannerDetectsSeams(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("svc/seam.go", `package svc

import rmq "tmf/pkg/rabbitmq"

var (
	newConsumer = rmq.NewConsumer
	newWithConn = rmq.NewConsumerWithConnection
	notConsumer = rmq.NewPublisher
	plain       = func(a, b, c string) {}
)
`)
	write("svc/use.go", `package svc

func run(cfg struct{ Q string }) {
	newConsumer("u", "x", "q.seam.literal")
	newWithConn("u", "x", cfg.Q)
	notConsumer("u", "x", "q.not.consumer")
	plain("u", "x", "q.plain.func")
	other("u", "x", "q.other")
	newConsumerFunc("u", "x", "q.func")
	rabbitmq.NewConsumer("u", "x", "q.direct")
}
`)
	write("other/use.go", `package other

func run() {
	newConsumer("u", "x", "q.other.package.no.seam")
}
`)
	write("shadow/shadow.go", `package shadow

import "example.com/notrabbit"

var newConsumer = notrabbit.NewConsumer

func run() { newConsumer("u", "x", "q.shadow") }
`)
	lits, dyn := consumerQueuesInSource(t, root)
	want := []string{"q.direct", "q.func", "q.seam.literal"}
	if strings.Join(lits, ",") != strings.Join(want, ",") {
		t.Errorf("literals = %v, want %v", lits, want)
	}
	if len(dyn) != 1 || dyn[0] != "svc/use.go|cfg.Q" {
		t.Errorf("dynamic = %v, want [svc/use.go|cfg.Q]", dyn)
	}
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
