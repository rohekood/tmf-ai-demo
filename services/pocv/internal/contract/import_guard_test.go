package contract

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// contractImport is this package's import path. It exists for tests (it reads docs/ from the
// source tree at run time), so no non-test file may link it into a binary.
const contractImport = "tmf/services/pocv/internal/contract"

// nonTestImporters returns "file" for every non-test .go file under root that imports
// contractImport, plus the paths of all non-test .go files it parsed.
func nonTestImporters(t *testing.T, root string) (bad, scanned []string) {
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
			if strings.Trim(imp.Path.Value, `"`) == contractImport {
				bad = append(bad, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return bad, scanned
}

// TestContractIsImportedOnlyFromTests pins that the contract package, documented as test-only, is
// imported only from _test.go files across the repository.
func TestContractIsImportedOnlyFromTests(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	bad, scanned := nonTestImporters(t, root)
	for _, b := range bad {
		t.Errorf("non-test file imports the test-only contract package: %s", b)
	}
	// Non-vacuity: a wrong root would visit nothing and pass. pocv itself must have been reached.
	prefix := filepath.Join(root, "services", "pocv") + string(filepath.Separator)
	n := 0
	for _, p := range scanned {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	if n == 0 {
		t.Error("scan visited no non-test .go files under services/pocv (wrong root?)")
	}
	if len(scanned) < 50 {
		t.Errorf("scan visited only %d non-test .go files; expected the whole repository", len(scanned))
	}
}

// TestNonTestImportersFlagsNonTestImports proves the scan itself: it flags a non-test file and
// ignores a _test.go file importing the same package and the skipped directories.
func TestNonTestImportersFlagsNonTestImports(t *testing.T) {
	dir := t.TempDir()
	src := "package x\n\nimport _ \"" + contractImport + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package x\n"), 0o600); err != nil {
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
	got, scanned := nonTestImporters(t, dir)
	if len(got) != 1 || filepath.Base(got[0]) != "a.go" {
		t.Fatalf("want a finding for a.go only, got %v", got)
	}
	if len(scanned) != 2 {
		t.Fatalf("want a.go and b.go scanned (test files and skipped dirs ignored), got %v", scanned)
	}
}
