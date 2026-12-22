package domain_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// forbiddenTagKeys are persistence struct-tag keys. A tag needs no import, so the dependency
// guard cannot see it; persistence lives in internal/infrastructure/postgres (database/sql +
// lib/pq with hand-written SQL, no GORM models today); a gorm/db/sql tag on a domain struct
// would signal a persistence model leaking in.
// json tags stay allowed: the domain structs are also event payloads.
//
// The scan helper is deliberately duplicated per service (the same code lives in each service's
// domain tests, and in pocv): modules must stay standalone, and a shared test helper in pkg/
// would add a dependency edge to every service for the sake of ~40 lines.
//
// Sibling copies (apply any fix to all; the other five):
// services/pocv/internal/core/domain/purity_test.go,
// services/shopping-cart/internal/core/domain, services/customer-management/internal/domain,
// services/party-management/internal/domain and
// services/product-catalog-management/internal/core/domain (each persistence_tags_test.go,
// pocv's is purity_test.go).
var forbiddenTagKeys = []string{"gorm", "db", "sql"}

// persistenceTagViolations parses src (named filename; nil src reads the file) and returns one
// "file:line:col: ..." message per struct field carrying a forbidden persistence tag key. The
// position is that of the tag literal.
func persistenceTagViolations(filename string, src any) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		st, ok := n.(*ast.StructType)
		if !ok {
			return true
		}
		for _, field := range st.Fields.List {
			if field.Tag == nil {
				continue
			}
			raw, err := strconv.Unquote(field.Tag.Value)
			if err != nil {
				raw = field.Tag.Value
			}
			for _, key := range forbiddenTagKeys {
				if _, found := reflect.StructTag(raw).Lookup(key); found {
					out = append(out, fmt.Sprintf("%s: struct tag %q is a persistence tag; keep it in internal/infrastructure/postgres",
						fset.Position(field.Tag.Pos()), key))
				}
			}
		}
		return true
	})
	return out, nil
}

// TestDomainHasNoPersistenceStructTags scans every non-test Go file of the domain (and any
// subpackage), so new types are covered without editing this test.
func TestDomainHasNoPersistenceStructTags(t *testing.T) {
	scanned := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		scanned++
		bad, err := persistenceTagViolations(path, nil)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		for _, msg := range bad {
			t.Error(msg)
		}
		return nil
	})
	require.NoError(t, err)
	assert.NotZero(t, scanned, "no domain source files scanned; the walk is broken")
}

// The checker must fire: gorm, db and sql tags are flagged with file:line:col, json is not.
func TestPersistenceTagCheckerFlagsTags(t *testing.T) {
	src := "package domain\n\n" +
		"type A struct {\n" +
		"\tID string `gorm:\"primaryKey\" json:\"id\"`\n" +
		"\tB  string `db:\"b\"`\n" +
		"\tC  string `sql:\"c\"`\n" +
		"\tD  string `json:\"d\"`\n" +
		"\tE  string\n" +
		"}\n"
	bad, err := persistenceTagViolations("fixture.go", src)
	require.NoError(t, err)
	want := []string{
		`fixture.go:4:12: struct tag "gorm" is a persistence tag; keep it in internal/infrastructure/postgres`,
		`fixture.go:5:12: struct tag "db" is a persistence tag; keep it in internal/infrastructure/postgres`,
		`fixture.go:6:12: struct tag "sql" is a persistence tag; keep it in internal/infrastructure/postgres`,
	}
	assert.Equal(t, want, bad)
}

func TestPersistenceTagCheckerSyntaxError(t *testing.T) {
	_, err := persistenceTagViolations("bad.go", "not go")
	assert.Error(t, err)
}
