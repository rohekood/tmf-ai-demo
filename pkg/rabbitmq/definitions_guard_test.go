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
				if sel, ok := v.(*ast.SelectorExpr); ok && isConsumerCtorRef(sel, imports) {
					seams = append(seams, vs.Names[i].Name)
				}
			}
		}
	}
	return seams
}

// isConsumerCtorRef reports whether sel is rabbitmq.NewConsumer or
// rabbitmq.NewConsumerWithConnection, qualified by one of the file's import names.
func isConsumerCtorRef(sel *ast.SelectorExpr, imports map[string]bool) bool {
	if sel.Sel.Name != "NewConsumer" && sel.Sel.Name != "NewConsumerWithConnection" {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && imports[x.Name]
}

// unsupportedConsumerRefs returns "<line>|<expression>" for every reference to
// rabbitmq.NewConsumer(WithConnection) in f that the scanner cannot follow. The
// supported shapes are a direct call, and the initialiser of a package-level var
// (the test seam consumerSeams tracks). Anything else, such as a struct-field
// seam (s.newConsumer = rabbitmq.NewConsumer), a var declared inside a function,
// a func value passed as an argument or returned, or a composite-literal field,
// hides the queue names consumed through it, so it is reported instead of being
// skipped silently.
func unsupportedConsumerRefs(fset *token.FileSet, f *ast.File) []string {
	imports := rabbitmqImportNames(f)
	if len(imports) == 0 {
		return nil
	}
	supported := map[*ast.SelectorExpr]bool{}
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
			for _, v := range vs.Values {
				if sel, ok := v.(*ast.SelectorExpr); ok {
					supported[sel] = true
				}
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				supported[sel] = true
			}
		}
		return true
	})
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && isConsumerCtorRef(sel, imports) && !supported[sel] {
			out = append(out, strconv.Itoa(fset.Position(sel.Pos()).Line)+"|"+types.ExprString(sel))
		}
		return true
	})
	return out
}

// pkgStrings holds, for one package directory, the package-level string
// constants and the package-level vars initialised with a string literal that
// are never reassigned, so a queue argument naming one can be resolved.
type pkgStrings struct {
	values   map[string]string
	specs    map[*ast.ValueSpec]bool
	assigned map[string]bool
	vars     map[string]bool
}

func newPkgStrings() *pkgStrings {
	return &pkgStrings{values: map[string]string{}, specs: map[*ast.ValueSpec]bool{}, assigned: map[string]bool{}, vars: map[string]bool{}}
}

// addDecls records f's package-level string const and var declarations.
func (p *pkgStrings) addDecls(f *ast.File) {
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			p.specs[vs] = true
			if len(vs.Values) != len(vs.Names) {
				continue
			}
			for i, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				if q, err := strconv.Unquote(lit.Value); err == nil {
					p.values[vs.Names[i].Name] = q
					p.vars[vs.Names[i].Name] = gd.Tok == token.VAR
				}
			}
		}
	}
}

// refersToPackageLevel reports whether id denotes a package-level object: the
// parser leaves Obj nil for names declared in another file of the package, and
// sets it to the declaring spec otherwise, so a local shadow is told apart.
func (p *pkgStrings) refersToPackageLevel(id *ast.Ident) bool {
	if id.Obj == nil {
		return true
	}
	vs, ok := id.Obj.Decl.(*ast.ValueSpec)
	return ok && p.specs[vs]
}

// markAssigned records package-level names that f writes, which disqualifies a
// var from resolution. Every way Go writes a variable is covered or ruled out:
//   - AssignStmt with any operator (=, +=, ...; also select-case receives);
//   - IncDecStmt;
//   - RangeStmt with = (not :=) as Key or Value;
//   - &x, which is the only way x reaches a pointer-taking func (strings have
//     no methods, so there is no pointer-receiver method value either);
//   - pkg.Var = ... from another package: impossible for an unexported var, so
//     resolve only treats unexported vars as resolvable (exported vars are
//     never resolved; consts are immutable and always resolve).
//
// Writes in _test.go files are out of scope: those files are not scanned.
func (p *pkgStrings) markAssigned(f *ast.File) {
	mark := func(e ast.Expr) {
		if id, ok := e.(*ast.Ident); ok && p.refersToPackageLevel(id) {
			p.assigned[id.Name] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok != token.DEFINE {
				for _, l := range x.Lhs {
					mark(l)
				}
			}
		case *ast.RangeStmt:
			if x.Tok != token.DEFINE {
				mark(x.Key)
				mark(x.Value)
			}
		case *ast.IncDecStmt:
			mark(x.X)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				mark(x.X)
			}
		}
		return true
	})
}

// resolve returns the string value of arg when it is an identifier bound to a
// package-level string const, or to a never-reassigned string-literal var.
func (p *pkgStrings) resolve(arg ast.Expr) (string, bool) {
	id, ok := arg.(*ast.Ident)
	if !ok || !p.refersToPackageLevel(id) {
		return "", false
	}
	q, ok := p.values[id.Name]
	if !ok {
		return "", false
	}
	if p.vars[id.Name] && (p.assigned[id.Name] || ast.IsExported(id.Name)) {
		return "", false
	}
	return q, true
}

// consumerQueuesInSource finds every string-literal queue name passed to a
// consumer constructor in non-test Go files under root: NewConsumer,
// NewConsumerWithConnection, the newConsumerFunc wrapper, or any package-level
// var aliasing rabbitmq.NewConsumer(WithConnection) in the same package.
// A queue argument that is an identifier bound to a package-level string const
// (or a never-written, unexported string-literal var) of the same package counts
// as a literal. Calls whose queue argument is otherwise not a literal are returned as
// "<relative path>|<expression>" keys in dynamic. References to the constructors
// in a shape the scanner cannot follow (see unsupportedConsumerRefs) are returned
// as "<relative path>:<line>|<expression>" in unsupported, so a new seam form
// fails the guard loudly instead of its queues going unchecked.
func consumerQueuesInSource(t *testing.T, root string) (literals, dynamic, unsupported []string) {
	t.Helper()
	found := map[string]bool{}
	dyn := map[string]bool{}
	unsup := map[string]bool{}
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	seamsByDir := map[string]map[string]bool{}
	strsByDir := map[string]*pkgStrings{}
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
		if strsByDir[dir] == nil {
			strsByDir[dir] = newPkgStrings()
		}
		strsByDir[dir].addDecls(f)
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
		strsByDir[filepath.Dir(path)].markAssigned(f)
	}
	for path, f := range files {
		for _, u := range unsupportedConsumerRefs(fset, f) {
			rel, _ := filepath.Rel(root, path)
			line, expr, _ := strings.Cut(u, "|")
			unsup[filepath.ToSlash(rel)+":"+line+"|"+expr] = true
		}
		strs := strsByDir[filepath.Dir(path)]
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
			if q, ok := strs.resolve(call.Args[2]); ok {
				found[q] = true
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
	for u := range unsup {
		unsupported = append(unsupported, u)
	}
	sort.Strings(literals)
	sort.Strings(dynamic)
	sort.Strings(unsupported)
	return literals, dynamic, unsupported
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
	write("res/a.go", `package res

const (
	constQ = "q.res.const"
	other  = 1
)

var (
	varQ      = "q.res.var"
	changedQ  = "q.res.changed"
	addressQ  = "q.res.address"
	computedQ = prefix + "x"
	rangeQ    = "q.res.range"
	rangeKQ   = "q.res.rangekey"
	incQ      = "q.res.inc"
	opQ       = "q.res.op"
	ExportedQ = "q.res.exported"
	defineQ   = "q.res.define"
)

const prefix = "q."

func init() { changedQ = "other" }
`)
	write("res/b.go", `package res

func run() {
	newConsumerFunc("u", "x", constQ)
	newConsumerFunc("u", "x", varQ)
	newConsumerFunc("u", "x", changedQ)
	newConsumerFunc("u", "x", addressQ)
	newConsumerFunc("u", "x", computedQ)
	newConsumerFunc("u", "x", unknownQ)
	newConsumerFunc("u", "x", other)
	newConsumerFunc("u", "x", rangeQ)
	newConsumerFunc("u", "x", rangeKQ)
	newConsumerFunc("u", "x", incQ)
	newConsumerFunc("u", "x", opQ)
	newConsumerFunc("u", "x", ExportedQ)
	newConsumerFunc("u", "x", defineQ)
	_ = &addressQ
	for _, rangeQ = range []string{"a"} {
	}
	for rangeKQ = range []string{"a"} {
	}
	for _, defineQ := range []string{"a"} {
		_ = defineQ
	}
	for range []string{"a"} {
	}
	incQ++
	opQ += "x"
}

func shadowed() {
	const constQ = "q.res.local"
	newConsumerFunc("u", "x", constQ)
	local := "q.res.local.var"
	newConsumerFunc("u", "x", local)
}
`)
	lits, dyn, unsup := consumerQueuesInSource(t, root)
	if len(unsup) != 0 {
		t.Errorf("unexpected unsupported references %v", unsup)
	}
	want := []string{"q.direct", "q.func", "q.res.const", "q.res.define", "q.res.var", "q.seam.literal"}
	if strings.Join(lits, ",") != strings.Join(want, ",") {
		t.Errorf("literals = %v, want %v", lits, want)
	}
	wantDyn := []string{"res/b.go|ExportedQ", "res/b.go|addressQ", "res/b.go|changedQ", "res/b.go|computedQ", "res/b.go|constQ", "res/b.go|incQ", "res/b.go|local", "res/b.go|opQ", "res/b.go|other", "res/b.go|rangeKQ", "res/b.go|rangeQ", "res/b.go|unknownQ", "svc/use.go|cfg.Q"}
	if strings.Join(dyn, ",") != strings.Join(wantDyn, ",") {
		t.Errorf("dynamic = %v, want %v", dyn, wantDyn)
	}
}

// TestConsumerScannerRejectsUnsupportedSeams proves that a constructor reference
// the scanner cannot follow (struct-field seam, function-local var, func value
// passed or returned, composite-literal field, constructor under an alias) is
// reported rather than silently skipped, while the supported shapes are not.
func TestConsumerScannerRejectsUnsupportedSeams(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := `package svc

import rmq "tmf/pkg/rabbitmq"

type server struct{ newConsumer func(a, b, c string) }

var ok = rmq.NewConsumer

var okGroup, okConn = rmq.NewConsumer, rmq.NewConsumerWithConnection

func supported() { rmq.NewConsumer("u", "x", "q.ok") }

func fieldSeam(s *server) { s.newConsumer = rmq.NewConsumer }

func localSeam() {
	local := rmq.NewConsumerWithConnection
	_ = local
}

func passed() { use(rmq.NewConsumer) }

func returned() func() { return rmq.NewConsumer }

var literal = server{newConsumer: rmq.NewConsumer}

func use(any) {}
`
	if err := os.WriteFile(filepath.Join(root, "svc", "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	// A file that does not import pkg/rabbitmq is never flagged.
	if err := os.WriteFile(filepath.Join(root, "svc", "b.go"), []byte("package svc\n\nvar other = x.NewConsumer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, unsup := consumerQueuesInSource(t, root)
	want := []string{
		"svc/a.go:13|rmq.NewConsumer",
		"svc/a.go:16|rmq.NewConsumerWithConnection",
		"svc/a.go:20|rmq.NewConsumer",
		"svc/a.go:22|rmq.NewConsumer",
		"svc/a.go:24|rmq.NewConsumer",
	}
	if strings.Join(unsup, ",") != strings.Join(want, ",") {
		t.Errorf("unsupported = %v, want %v", unsup, want)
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

	consumed, dynamic, unsupported := consumerQueuesInSource(t, filepath.Join("..", "..", "services"))
	for _, u := range unsupported {
		t.Errorf("%s references rabbitmq.NewConsumer(WithConnection) in a form the scanner cannot follow; use a package-level var seam (var newConsumer = rabbitmq.NewConsumer) or a direct call, or extend consumerQueuesInSource", u)
	}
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

// TestDefinitionsBindBFFEventsToDomainExchanges pins that the BFF /ws/events queue
// receives the events a user can act on: the BFF consumes q.bff.events, which was
// bound to catalog_events only, so evt.order.saga.status.changed (pocv,
// ex.domain.order) and evt.qual.checked (qualification, ex.domain.market) never
// reached any user's WebSocket. The domain exchanges are bound narrowly (not evt.#):
// every other event carries no X-User-ID and would only be a wasted delivery.
func TestDefinitionsBindBFFEventsToDomainExchanges(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var defs struct {
		Bindings []struct {
			Source, Destination string
			DestinationType     string `json:"destination_type"`
			Key                 string `json:"routing_key"`
		} `json:"bindings"`
	}
	if err := json.Unmarshal(raw, &defs); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"catalog_events":   "evt.#",
		"ex.domain.order":  "evt.order.saga.#",
		"ex.domain.market": "evt.qual.#",
	}
	got := map[string][]string{}
	for _, b := range defs.Bindings {
		if b.Destination == "q.bff.events" && b.DestinationType == "queue" {
			got[b.Source] = append(got[b.Source], b.Key)
		}
	}
	for ex, key := range want {
		if len(got[ex]) != 1 || got[ex][0] != key {
			t.Errorf("q.bff.events must be bound to %s with exactly %s, got %v", ex, key, got[ex])
		}
	}
	if len(got) != len(want) {
		t.Errorf("q.bff.events has bindings from unexpected exchanges: %v", got)
	}
}
