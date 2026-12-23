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
var testOnlyImports = []string{"tmf/pkg/rabbitmq/rabbittest", "tmf/pkg/rabbitmq/topologytest"}

// forbiddenImports returns "file: import" for every non-test .go file under root that imports a
// test-only package.
func forbiddenImports(t *testing.T, root string) []string {
	t.Helper()
	var bad []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".worktrees", "node_modules":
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
	return bad
}

// TestTestOnlyPackagesAreImportedOnlyFromTests pins that rabbittest and topologytest, documented
// as test helpers, are imported only from _test.go files across the repository.
func TestTestOnlyPackagesAreImportedOnlyFromTests(t *testing.T) {
	for _, b := range forbiddenImports(t, filepath.Join("..", "..")) {
		t.Errorf("non-test file imports a test-only package: %s", b)
	}
}

// TestForbiddenImportsFlagsNonTestImports proves the scan itself: it flags a non-test file and
// ignores a _test.go file importing the same packages.
func TestForbiddenImportsFlagsNonTestImports(t *testing.T) {
	dir := t.TempDir()
	src := "package x\n\nimport _ \"tmf/pkg/rabbitmq/rabbittest\"\nimport _ \"tmf/pkg/rabbitmq/topologytest\"\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := forbiddenImports(t, dir); len(got) != 2 {
		t.Fatalf("want 2 findings for a.go only, got %v", got)
	}
}
