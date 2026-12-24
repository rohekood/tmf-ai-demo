package rabbitmq_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPackageHasNoParallelTests guards TestSupervise_AbandonedRedialsDoNotLeakGoroutines, which
// compares process-wide goroutine counts and is perturbed by any test running concurrently.
// Rather than add a dependency (goleak is not a direct dependency), the package forbids
// t.Parallel / b.Parallel outright; a test that needs parallelism must first make the leak test
// immune (for instance with goleak.IgnoreCurrent) and then relax this guard.
func TestPackageHasNoParallelTests(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	fset := token.NewFileSet()
	for _, f := range files {
		parsed, err := parser.ParseFile(fset, f, nil, 0)
		require.NoError(t, err)
		ast.Inspect(parsed, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parallel" {
				t.Errorf("%s: %s calls Parallel; this would perturb the goroutine-leak test",
					fset.Position(call.Pos()), f)
			}
			return true
		})
	}
}
