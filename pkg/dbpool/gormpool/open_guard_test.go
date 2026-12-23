package gormpool_test

import (
	"go/ast"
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
	gormPath = "gorm.io/gorm"
	// ownDir is gormpool's own directory relative to the repo root: the one place that opens a
	// gorm handle directly. Matched by path, never by directory name.
	ownDir = "pkg/dbpool/gormpool"
	// minScannedFiles is a floor on the non-test Go files the walk must read (about 190 today),
	// so a wrong root or a broken skip rule cannot turn the guard into a no-op.
	minScannedFiles = 100
)

// allowedDirectOpens are the non-test files (repo-root relative, slash separated) permitted to
// reference gorm.Open directly, with the reason. Adding an entry is a deliberate decision: such a
// service must pin its own "fails startup when the pool cannot be bounded" test.
var allowedDirectOpens = map[string]string{
	"services/pocv/internal/app/app.go": "openDB bounds the pool itself from a dbpool.Config and fails when gorm has no *sql.DB (pinned by the pocv app tests)",
}

// directOpens returns the non-test Go files under root, outside gormpool's own directory, that
// reference gorm.Open (called or taken as a value, under whatever name gorm.io/gorm is imported
// as), as slash-separated paths relative to root, and how many non-test Go files it scanned.
func directOpens(t *testing.T, root string) (found []string, scanned int) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".git", ".worktrees":
				return filepath.SkipDir
			}
			if rel == ownDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		scanned++
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			return err
		}
		names := map[string]bool{}
		for _, imp := range file.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p != gormPath {
				continue
			}
			name := "gorm"
			if imp.Name != nil {
				name = imp.Name.Name
			}
			names[name] = true
		}
		hit := false
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Open" {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && names[id.Name] {
				hit = true
			}
			return true
		})
		if hit {
			found = append(found, rel)
		}
		return nil
	})
	require.NoError(t, err)
	return found, scanned
}

// TestServicesOpenGormOnlyThroughGormpool turns "revisit if a service injects its own dialector"
// into a failing test: non-test code anywhere in the repository must open a GORM handle through
// gormpool.Open (which fails rather than return an unbounded pool), not through gorm.Open.
//
// Run it with -count=1: it reads files outside this module (the services), which Go's test cache
// does not track, so a cached local run can be a stale pass. scripts/coverage-gate.sh and CI do
// pass -count=1. It also needs the full monorepo checkout (go.work at the repository root), so it
// fails when pkg is tested on its own.
func TestServicesOpenGormOnlyThroughGormpool(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(root, "go.work"), "the scan must start at the repository root")
	found, scanned := directOpens(t, root)
	assert.GreaterOrEqual(t, scanned, minScannedFiles, "the walk scanned suspiciously few files: wrong root or broken skip rule")
	for _, f := range found {
		_, ok := allowedDirectOpens[f]
		assert.True(t, ok, "%s calls gorm.Open directly: use gormpool.Open so a handle whose pool cannot be bounded fails startup", f)
	}
	for f := range allowedDirectOpens {
		assert.Contains(t, found, f, "allowlist entry %s no longer opens gorm directly: remove it", f)
	}
}

func TestDirectOpens_FlagsOnlyNonTestGormOpen(t *testing.T) {
	root := t.TempDir()
	write := func(rel, src string) {
		path := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
	}
	call := "package p\nimport \"gorm.io/gorm\"\nfunc f() { _, _ = gorm.Open(nil) }\n"
	write("svc/call.go", call)
	write("svc/call_test.go", call)
	write("svc/alias.go", "package p\nimport g \"gorm.io/gorm\"\nfunc f() { _, _ = g.Open(nil) }\n")
	write("svc/value.go", "package p\nimport \"gorm.io/gorm\"\nvar open = gorm.Open\n")
	write("svc/other.go", "package p\nimport \"gorm.io/gorm\"\nvar _ = gorm.Config{}\n")
	write("svc/unrelated.go", "package p\nimport \"database/sql\"\nfunc f() { _, _ = sql.Open(\"x\", \"y\") }\n")
	write("svc/shadow.go", "package p\nfunc f(gorm interface{ Open() }) { gorm.Open() }\n")
	write("svc/node_modules/x.go", call)
	write("pkg/dbpool/gormpool/own.go", call)
	write("svc/internal/pkg/dbpool/gormpool/nested.go", call)

	found, scanned := directOpens(t, root)
	assert.Equal(t, []string{
		"svc/alias.go",
		"svc/call.go",
		"svc/internal/pkg/dbpool/gormpool/nested.go",
		"svc/value.go",
	}, found)
	assert.Equal(t, 7, scanned, "the test file, node_modules and gormpool's own directory are not read")
}
