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

const writeguardPath = "tmf/pkg/writeguard"

// productionImporters returns the non-test Go files under root that import pkg/writeguard,
// outside the package's own directory. The package is a test aid (see its doc): a production
// import would put the scanner into a service binary.
func productionImporters(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".git", ".worktrees", "writeguard":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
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
	return found
}

func TestProductionCodeNeverImportsWriteguard(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(root, "go.work"), "the scan must start at the repository root")
	assert.Empty(t, productionImporters(t, root),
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

	assert.Equal(t, []string{
		filepath.Join(root, "svc", "internal", "writeguard", "nested.go"),
		filepath.Join(root, "svc", "prod.go"),
	}, productionImporters(t, root))
}
