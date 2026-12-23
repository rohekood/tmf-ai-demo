package writeguard_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	writeguardPath = "tmf/pkg/writeguard"
	// ownDir is the package's own directory relative to the repo root: the only place allowed to
	// mention the package's import path. Only files directly in it are exempt: its subdirectories
	// are separate packages and are scanned like any other production code. Matched by path, never
	// by directory name, so a nested directory that merely shares the name is still scanned.
	ownDir = "pkg/writeguard"
	// minScannedFiles is a floor on the non-test Go files the repo-root walk must read (about 190
	// today). It keeps a wrong root or a broken skip rule from turning the guard into a no-op.
	minScannedFiles = 100
)

// productionImporters returns the non-test Go files under root that import pkg/writeguard,
// outside the package's own directory, and how many non-test Go files it scanned. The package
// is a test aid (see its doc): a production import would put the scanner into a service binary.
func productionImporters(t *testing.T, root string) (found []string, scanned int) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".git", ".worktrees":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		if filepath.ToSlash(rel) == ownDir {
			return nil
		}
		scanned++
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == writeguardPath {
				found = append(found, path)
			}
		}
		return nil
	})
	require.NoError(t, err)
	return found, scanned
}

func TestProductionCodeNeverImportsWriteguard(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(root, "go.work"), "the scan must start at the repository root")
	found, scanned := productionImporters(t, root)
	assert.GreaterOrEqual(t, scanned, minScannedFiles, "the walk scanned suspiciously few files: wrong root or broken skip rule")
	assert.Empty(t, found,
		"pkg/writeguard is a test aid: import it from _test.go files only, never from code a service binary builds")
}

func TestProductionImporters_FlagsOnlyNonTestImports(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		path := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
	}
	imp := "package p\nimport \"" + writeguardPath + "\"\nvar _ = writeguard.Config{}\n"
	write("svc/prod.go", imp)
	write("svc/prod_test.go", imp)
	write("svc/other.go", "package p\nimport \"fmt\"\nvar _ = fmt.Sprint\n")
	write("svc/node_modules/x.go", imp)
	write("pkg/writeguard/own.go", imp)
	write("svc/internal/writeguard/nested.go", imp)
	write("pkg/writeguard/sub/sub.go", imp)
	write("pkg/writeguard/sub/sub_test.go", imp)
	write("pkg/writeguardx/x.go", imp)

	found, scanned := productionImporters(t, root)
	assert.Equal(t, []string{
		filepath.Join(root, "pkg", "writeguard", "sub", "sub.go"),
		filepath.Join(root, "pkg", "writeguardx", "x.go"),
		filepath.Join(root, "svc", "internal", "writeguard", "nested.go"),
		filepath.Join(root, "svc", "prod.go"),
	}, found)
	assert.Equal(t, 5, scanned, "prod.go, other.go, nested.go, sub.go and the sibling x.go are read; test files, node_modules and the package's own files are not")
}
