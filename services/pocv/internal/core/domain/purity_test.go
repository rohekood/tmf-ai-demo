package domain

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// forbiddenDeps are the infrastructure libraries the domain must never depend on, directly or
// transitively (docs/ARCHITECTURE.md s.2.2, docs/architecture/POSTGRES_STANDARDS.md s.2):
// persistence (gorm, pgx, database/sql drivers), messaging (amqp, the shared rabbitmq package)
// and HTTP (gin). Persistence models live in internal/adapter/repository.
var forbiddenDeps = []string{
	"gorm.io/",
	"github.com/jackc/pgx",
	"github.com/lib/pq",
	"github.com/rabbitmq/amqp091-go",
	"github.com/streadway/amqp",
	"tmf/pkg/rabbitmq",
	"github.com/gin-gonic/gin",
}

// forbiddenIn returns the packages of deps that match a forbidden prefix.
func forbiddenIn(deps []string) []string {
	var bad []string
	for _, d := range deps {
		for _, f := range forbiddenDeps {
			if strings.HasPrefix(d, f) {
				bad = append(bad, d)
				break
			}
		}
	}
	return bad
}

func listDeps(t *testing.T, pkg string) []string {
	t.Helper()
	out, err := exec.Command("go", "list", "-deps", pkg).Output()
	if err != nil {
		t.Fatalf("go list -deps %s: %v", pkg, err)
	}
	return strings.Fields(string(out))
}

// TestDomainHasNoInfrastructureDependencies fails when the domain package imports gorm, amqp or
// gin, even through another package.
func TestDomainHasNoInfrastructureDependencies(t *testing.T) {
	if bad := forbiddenIn(listDeps(t, ".")); len(bad) > 0 {
		t.Errorf("the domain package must not depend on infrastructure, found: %v", bad)
	}
}

// The guard must catch a real violation: the repository adapter depends on gorm.
func TestForbiddenDepsDetectsInfrastructure(t *testing.T) {
	bad := forbiddenIn(listDeps(t, "tmf/services/pocv/internal/adapter/repository"))
	found := false
	for _, d := range bad {
		if strings.HasPrefix(d, "gorm.io/") {
			found = true
		}
	}
	if !found {
		t.Errorf("the guard did not flag gorm in the repository adapter's dependencies: %v", bad)
	}
}

// forbiddenTagKeys are persistence struct-tag keys. A tag needs no import, so the dependency guard
// above cannot see it; persistence models (and their tags) live in internal/adapter/repository.
// json tags stay allowed: the domain structs are also event payloads.
//
// This helper is deliberately duplicated per service (modules stay standalone; the rationale is in
// the siblings). Sibling copies (apply any fix to all): services/shopping-cart/internal/core/domain,
// services/customer-management/internal/domain, services/party-management/internal/domain,
// services/product-catalog-management/internal/core/domain and
// services/qualification/internal/core/domain (each persistence_tags_test.go).
var forbiddenTagKeys = []string{"gorm", "db", "sql"}

// persistenceTagViolations parses src (named filename) and returns one "file:line:col: ..." message per
// struct field carrying a forbidden persistence tag key.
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
					out = append(out, fmt.Sprintf("%s: struct tag %q is a persistence tag; keep it in internal/adapter/repository",
						fset.Position(field.Tag.Pos()), key))
				}
			}
		}
		return true
	})
	return out, nil
}

// TestDomainHasNoPersistenceStructTags scans every non-test Go file of the package.
func TestDomainHasNoPersistenceStructTags(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	scanned := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		scanned++
		bad, err := persistenceTagViolations(file, nil)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, msg := range bad {
			t.Error(msg)
		}
	}
	if scanned == 0 {
		t.Fatal("no domain source files scanned")
	}
}

// The tag checker must fire: gorm, db and sql tags are flagged with file:line:col, json is not.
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
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) != 3 {
		t.Fatalf("want 3 violations, got %d: %v", len(bad), bad)
	}
	for i, line := range []string{"fixture.go:4:", "fixture.go:5:", "fixture.go:6:"} {
		if !strings.HasPrefix(bad[i], line) {
			t.Errorf("violation %d = %q, want prefix %q", i, bad[i], line)
		}
	}
}

func TestPersistenceTagCheckerSyntaxError(t *testing.T) {
	if _, err := persistenceTagViolations("bad.go", "not go"); err == nil {
		t.Error("want a parse error")
	}
}
