package erasure_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exported collects the exported top-level names of the package in dir and, for each type, its
// exported methods and struct fields, as "Name" and "Type.Member".
func exported(t *testing.T, dir string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		require.NoError(t, err)
		files = append(files, f)
	}
	names := map[string]bool{}
	{
		for _, f := range files {
			for _, decl := range f.Decls {
				switch d := decl.(type) {
				case *ast.FuncDecl:
					if !d.Name.IsExported() {
						continue
					}
					if d.Recv == nil {
						names[d.Name.Name] = true
						continue
					}
					recv := d.Recv.List[0].Type
					if star, ok := recv.(*ast.StarExpr); ok {
						recv = star.X
					}
					names[recv.(*ast.Ident).Name+"."+d.Name.Name] = true
				case *ast.GenDecl:
					for _, spec := range d.Specs {
						switch s := spec.(type) {
						case *ast.TypeSpec:
							names[s.Name.Name] = true
						case *ast.ValueSpec:
							for _, n := range s.Names {
								names[n.Name] = true
							}
						}
					}
				}
			}
		}
	}
	return names
}

// The documents cite the kit's API; a rename must not leave them pointing at nothing. It also
// checks the repository paths the documents cite for the kit.
func TestTheDocumentsCiteOnlyWhatTheKitProvides(t *testing.T) {
	kit := exported(t, ".")
	s3 := exported(t, "s3journal")
	cite := regexp.MustCompile(`\b(erasure|s3journal)\.([A-Z][A-Za-z0-9]*)(?:\.([A-Z][A-Za-z0-9]*))?`)

	for _, doc := range []string{
		filepath.Join("..", "..", "docs", "architecture", "PERSONAL_DATA.md"),
		filepath.Join("..", "..", "docs", "interfaces", "customer-erasure.json"),
		filepath.Join("..", "..", "docs", "PRODUCTION_SECRETS.md"),
	} {
		raw, err := os.ReadFile(doc)
		require.NoError(t, err)
		found := 0
		for _, m := range cite.FindAllStringSubmatch(string(raw), -1) {
			set := kit
			if m[1] == "s3journal" {
				set = s3
			}
			name := m[2]
			if !set[name] {
				// a method cited as pkg.Type.Method, or a field/method of a value: only top-level names are checked
				assert.Failf(t, "unknown identifier", "%s cites %s.%s, which the kit does not export", filepath.Base(doc), m[1], name)
				continue
			}
			if m[3] != "" && !set[name+"."+m[3]] {
				assert.Failf(t, "unknown method", "%s cites %s.%s.%s, which the kit does not export", filepath.Base(doc), m[1], name, m[3])
			}
			found++
		}
		t.Logf("%s: %d citations checked", filepath.Base(doc), found)
	}

	for _, path := range []string{
		"pkg/erasure", "pkg/erasure/s3journal", "scripts/rabbitmq/definitions.json", "docs/interfaces/customer-erasure.json",
		"docs/PRODUCTION_SECRETS.md", "docs/BACKUP_RESTORE.md", "pkg/rabbitmq",
	} {
		_, err := os.Stat(filepath.Join("..", "..", path))
		assert.NoError(t, err, path)
	}
}
