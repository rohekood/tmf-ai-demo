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

// recordedSeams lists the service source files that reference rabbitmq.NewConsumer or
// rabbitmq.NewConsumerWithConnection, each exactly once, as the initialiser of a constructor seam
// (a package-level var such as newConsumerFunc) or in the func that builds the consumer. Every
// such file has a test that swaps that seam for a Recorder and calls AssertConsumes, so each
// consumer a service constructs is recorded from the real call, whatever its queue argument is.
var recordedSeams = []string{
	"customer-management/cmd/server/main.go",
	"demo-ui/bff/cmd/server/main.go",
	"pocv/cmd/mock-billing/main.go",
	"pocv/internal/app/app.go",
	"product-catalog-management/cmd/server/main.go",
	"qualification/cmd/server/main.go",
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
// topologytest.AssertConsumes. It checks the file on disk rather than asking git whether it is
// tracked: a CI checkout holds only tracked files, so a gitignored or never-added topology test is
// absent there and fails, while the check still works where there is no git (module-standalone
// runs, source archives).
func topologyTestCallsAssertConsumes(dir string) error {
	path := filepath.Join(dir, "topology_test.go")
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("has a recorded consumer seam but no topology_test.go (missing, or gitignored and so absent from CI): %w", err)
	}
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		return fmt.Errorf("cannot parse topology_test.go: %w", err)
	}
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "AssertConsumes" {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); ok && x.Name == "topologytest" {
			found = true
		}
		return true
	})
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
	put("package x\n\nfunc f() { other.AssertConsumes(); topologytest.Other(); g() }\n")
	if err := topologyTestCallsAssertConsumes(dir); err == nil || !strings.Contains(err.Error(), "does not call") {
		t.Errorf("no call: err = %v", err)
	}
	put("package x\n\nfunc f() { topologytest.AssertConsumes(t, &rec, \"q\") }\n")
	if err := topologyTestCallsAssertConsumes(dir); err != nil {
		t.Errorf("with call: err = %v", err)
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
