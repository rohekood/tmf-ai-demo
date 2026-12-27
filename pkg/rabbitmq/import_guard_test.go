package rabbitmq

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testOnlyImports are packages that exist for tests and must never be linked into a binary.
var testOnlyImports = []string{"tmf/pkg/rabbitmq/rabbittest", "tmf/pkg/rabbitmq/topologytest", "tmf/pkg/porttest", "tmf/pkg/apiauth/apiauthtest"}

// forbiddenImports returns "file: import" for every non-test .go file under root that imports a
// test-only package, plus the paths of all non-test .go files it parsed.
func forbiddenImports(t *testing.T, root string) (bad, scanned []string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".worktrees", "node_modules", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		scanned = append(scanned, path)
		for _, imp := range f.Imports {
			for _, banned := range testOnlyImports {
				if strings.Trim(imp.Path.Value, `"`) == banned {
					bad = append(bad, path+": "+banned)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bad, scanned
}

// TestTestOnlyPackagesAreImportedOnlyFromTests pins that rabbittest, topologytest and porttest, documented
// as test helpers, are imported only from _test.go files across the repository.
func TestTestOnlyPackagesAreImportedOnlyFromTests(t *testing.T) {
	root := filepath.Join("..", "..")
	bad, scanned := forbiddenImports(t, root)
	for _, b := range bad {
		t.Errorf("non-test file imports a test-only package: %s", b)
	}
	// Non-vacuity: a wrong root would visit nothing and pass. Every service must have been reached.
	for _, svc := range []string{"customer-management", "party-management", "pocv", "product-catalog-management", "qualification", "shopping-cart"} {
		prefix := filepath.Join(root, "services", svc) + string(filepath.Separator)
		n := 0
		for _, p := range scanned {
			if strings.HasPrefix(p, prefix) {
				n++
			}
		}
		if n == 0 {
			t.Errorf("scan visited no non-test .go files under services/%s (wrong root?)", svc)
		}
	}
	if len(scanned) < 50 {
		t.Errorf("scan visited only %d non-test .go files; expected the whole repository", len(scanned))
	}
}

// TestForbiddenImportsFlagsNonTestImports proves the scan itself: it flags a non-test file and
// ignores a _test.go file importing the same packages.
func TestForbiddenImportsFlagsNonTestImports(t *testing.T) {
	dir := t.TempDir()
	src := "package x\n\nimport _ \"tmf/pkg/rabbitmq/rabbittest\"\nimport _ \"tmf/pkg/rabbitmq/topologytest\"\nimport _ \"tmf/pkg/porttest\"\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, skipped := range []string{"vendor", "node_modules", ".git", ".worktrees"} {
		if err := os.MkdirAll(filepath.Join(dir, skipped), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, skipped, "v.go"), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, scanned := forbiddenImports(t, dir)
	if len(got) != 3 {
		t.Fatalf("want 3 findings for a.go only, got %v", got)
	}
	if len(scanned) != 1 {
		t.Fatalf("want only a.go scanned (test files and skipped dirs ignored), got %v", scanned)
	}
}
