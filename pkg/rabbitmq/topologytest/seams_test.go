package topologytest

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// topologytestImportPath is the import path of this package.
const topologytestImportPath = "tmf/pkg/rabbitmq/topologytest"

// recordedSeams lists the service source files that reference rabbitmq.NewConsumer or
// rabbitmq.NewConsumerWithConnection, each exactly once, as the initialiser of a constructor seam
// (a package-level var such as newConsumerFunc) or in the func that builds the consumer. Every
// such file has a test that swaps that seam for a Recorder and calls AssertConsumes, so each
// consumer a service constructs is recorded from the real call, whatever its queue argument is.
var recordedSeams = []string{
	"account-payment/cmd/server/main.go",
	"agreement/cmd/server/main.go",
	"appointment/cmd/server/main.go",
	"assurance/cmd/server/main.go",
	"billing-invoicing/cmd/server/main.go",
	"credit-check/cmd/server/main.go",
	"customer-engagement/cmd/server/main.go",
	"customer-management/cmd/server/main.go",
	"geo-address/cmd/server/main.go",
	"order-decomposition/cmd/server/main.go",
	"order-management/cmd/server/main.go",
	"pocv/cmd/mock-billing/main.go",
	"pocv/internal/app/app.go",
	"pricing/cmd/server/main.go",
	"product-catalog-management/cmd/server/main.go",
	"product-inventory/cmd/server/main.go",
	"qualification/cmd/server/main.go",
	"quote/cmd/server/main.go",
	"rating/cmd/server/main.go",
	"resource-allocation/cmd/server/main.go",
	"resource-inventory/cmd/server/main.go",
	"self-service/bff/cmd/server/main.go",
	"service-activation/cmd/server/main.go",
	"service-inventory/cmd/server/main.go",
	"service-ordering/cmd/server/main.go",
	"shopping-cart/cmd/server/main.go",
}

// consumerConstructorRefs returns, per file under root (slash-separated, relative), how often a
// non-test Go file references rabbitmq.NewConsumer or rabbitmq.NewConsumerWithConnection.
func consumerConstructorRefs(t *testing.T, root string) map[string]int {
	t.Helper()
	refs := map[string]int{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "NewConsumer" || sel.Sel.Name == "NewConsumerWithConnection") {
				rel, _ := filepath.Rel(root, path)
				refs[filepath.ToSlash(rel)]++
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return refs
}

// TestEveryServiceConsumerGoesThroughARecordedSeam fails when a service starts constructing a
// consumer outside the seams that the services' topology tests record, which is the one way a
// consumer could escape the definitions.json check.
func TestEveryServiceConsumerGoesThroughARecordedSeam(t *testing.T) {
	refs := consumerConstructorRefs(t, filepath.Join("..", "..", "..", "services"))
	var got []string
	for file, n := range refs {
		got = append(got, file)
		if n != 1 {
			t.Errorf("%s references the consumer constructors %d times; keep a single seam so the topology test records every consumer", file, n)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, recordedSeams) {
		t.Errorf("files constructing consumers = %v, want %v: a new consumer needs a constructor seam, a topology test using topologytest.Recorder, and an entry in recordedSeams", got, recordedSeams)
	}
	for _, seam := range recordedSeams {
		dir := filepath.Dir(seam)
		if err := topologyTestCallsAssertConsumes(filepath.Join("..", "..", "..", "services", dir)); err != nil {
			t.Errorf("package services/%s: %v", filepath.ToSlash(dir), err)
		}
	}
}

// topologyTestCallsAssertConsumes checks that dir holds a topology_test.go that calls
// AssertConsumes from the topologytest package (under whatever name the file imports it: plain,
// aliased or dot). It checks the file on disk rather than asking git whether it is tracked, so it
// works where there is no git (module-standalone runs, source archives). It fails on any checkout
// that lacks the file: a fresh clone, a harness or review worktree, the coverage-gate run. The
// call must sit inside a top-level func Test* (or a closure in one), so a never-invoked literal
// or a helper no test calls does not count. No CI workflow runs go test yet, so CI does not run
// it until ci-quality-gates lands.
func topologyTestCallsAssertConsumes(dir string) error {
	path := filepath.Join(dir, "topology_test.go")
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("has a recorded consumer seam but no topology_test.go (missing or gitignored, so absent from any checkout that lacks it): %w", err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return fmt.Errorf("cannot parse topology_test.go: %w", err)
	}
	name, dot := "", false
	for _, imp := range f.Imports {
		if strings.Trim(imp.Path.Value, "\"`") != topologytestImportPath {
			continue
		}
		switch {
		case imp.Name == nil:
			name = "topologytest"
		case imp.Name.Name == ".":
			dot = true
		default:
			name = imp.Name.Name
		}
	}
	if name == "" && !dot {
		return errors.New("topology_test.go does not import the topologytest package")
	}
	found := false
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv != nil || fd.Body == nil || !strings.HasPrefix(fd.Name.Name, "Test") {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				if x, ok := fn.X.(*ast.Ident); ok && name != "" && x.Name == name && fn.Sel.Name == "AssertConsumes" {
					found = true
				}
			case *ast.Ident:
				// Obj is nil unless the parser resolved the name to a local declaration, so a
				// closure or variable named AssertConsumes does not count as the dot import.
				if dot && fn.Name == "AssertConsumes" && fn.Obj == nil {
					found = true
				}
			}
			return true
		})
	}
	if !found {
		return errors.New("topology_test.go does not call topologytest.AssertConsumes")
	}
	return nil
}

func TestTopologyTestCallsAssertConsumes(t *testing.T) {
	dir := t.TempDir()
	if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "no topology_test.go") {
		t.Errorf("missing file: err = %v", err)
	}
	put := func(src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "topology_test.go"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("package x\n\nfunc (")
	if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "cannot parse") {
		t.Errorf("unparsable file: err = %v", err)
	}
	imp := "package x\n\nimport %s\"" + topologytestImportPath + "\"\n\nfunc TestF() { %s }\n"
	put("package x\n\nimport \"" + topologytestImportPath + "\"\n\nfunc f() { other.AssertConsumes(); topologytest.Other(); g() }\n")
	if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "does not call") {
		t.Errorf("no call: err = %v", err)
	}
	for _, c := range []struct{ name, alias, call string }{
		{"plain", "", "topologytest.AssertConsumes(t, &rec, \"q\")"},
		{"aliased", "tt ", "tt.AssertConsumes(t, &rec, \"q\")"},
		{"dot", ". ", "AssertConsumes(t, &rec, \"q\")"},
	} {
		put(fmt.Sprintf(imp, c.alias, c.call))
		if err := topologyTestCallsAssertConsumes(dir); err != nil {
			t.Errorf("%s import: err = %v", c.name, err)
		}
	}
	put(fmt.Sprintf(imp, "tt ", "topologytest.AssertConsumes(t, &rec, \"q\")"))
	if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "does not call") {
		t.Errorf("stale name after alias: err = %v", err)
	}
	put(fmt.Sprintf(imp, ". ", "other.AssertConsumes(); g()"))
	if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "does not call") {
		t.Errorf("dot import, no call: err = %v", err)
	}
	call := "topologytest.AssertConsumes(t, &rec, \"q\")"
	for _, c := range []struct{ name, body string }{
		{"file-level func literal", "var _ = func() { " + call + " }"},
		{"helper no Test calls", "func helper(t *testing.T) { " + call + " }"},
		{"method named Test", "func (s S) TestX() { " + call + " }"},
		{"dot import shadowed by local closure", "func TestX(t *testing.T) { AssertConsumes := func(...any) {}; AssertConsumes(t) }"},
	} {
		src := "package x\n\nimport \"" + topologytestImportPath + "\"\n\n" + c.body + "\n"
		if c.name == "dot import shadowed by local closure" {
			src = strings.Replace(src, "import \"", "import . \"", 1)
		}
		put(src)
		if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "does not call") {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
	for _, body := range []string{
		"func TestX(t *testing.T) { " + call + " }",
		"func TestX(t *testing.T) { t.Run(\"a\", func(t *testing.T) { " + call + " }) }",
	} {
		put("package x\n\nimport \"" + topologytestImportPath + "\"\n\n" + body + "\n")
		if err := topologyTestCallsAssertConsumes(dir); err != nil {
			t.Errorf("call inside Test: err = %v", err)
		}
	}
	put("package x\n\nfunc f() { topologytest.AssertConsumes(t, &rec, \"q\") }\n")
	if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "does not import") {
		t.Errorf("no import: err = %v", err)
	}
}

func TestConsumerConstructorRefs_CountsSelectors(t *testing.T) {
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
	write("a/a.go", "package a\n\nvar seam = rabbitmq.NewConsumerWithConnection\n\nfunc f() { rabbitmq.NewConsumer(1) }\n")
	write("a/a_test.go", "package a\n\nvar x = rabbitmq.NewConsumer\n")
	write("a/b.go", "package a\n\nvar y = rabbitmq.NewPublisher\n")
	write("node_modules/n.go", "package n\n\nvar z = rabbitmq.NewConsumer\n")
	refs := consumerConstructorRefs(t, root)
	if len(refs) != 1 || refs["a/a.go"] != 2 {
		t.Errorf("refs = %v, want only a/a.go with 2", refs)
	}
}
