package domain_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCartItem_MarshalJSON(t *testing.T) {
	item := domain.CartItem{
		ID:         "item-1",
		CartID:     "cart-1",
		OfferingID: "off-1",
		Quantity:   2,
		UnitAmount: 100.50,
		Currency:   "EUR",
	}

	b, err := json.Marshal(item)
	assert.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(b, &result)
	assert.NoError(t, err)

	assert.Equal(t, "item-1", result["id"])
	assert.Equal(t, float64(2), result["quantity"])

	priceMap, ok := result["price"].(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, 100.50, priceMap["amount"])
	assert.Equal(t, "EUR", priceMap["currency"])
}

// The domain must stay free of persistence and messaging frameworks
// (docs/ARCHITECTURE.md s.2.2, docs/architecture/POSTGRES_STANDARDS.md s.2).
// The pattern is recursive so future subpackages are covered too.
func TestDomainPackageHasNoInfrastructureDependencies(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "tmf/services/shopping-cart/internal/core/domain/...").CombinedOutput()
	require.NoError(t, err, string(out))
	for _, dep := range strings.Fields(string(out)) {
		for _, banned := range []string{"gorm.io", "amqp", "github.com/gin-gonic"} {
			assert.NotContains(t, dep, banned, "domain must not depend on %s", dep)
		}
	}
}

// The struct types are discovered by parsing the domain sources (this package
// and every subpackage), so new types are covered without editing this test.
func TestDomainHasNoGormTags(t *testing.T) {
	fset := token.NewFileSet()
	structs := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(file, func(n ast.Node) bool {
			st, ok := n.(*ast.StructType)
			if !ok {
				return true
			}
			structs++
			for _, f := range st.Fields.List {
				if f.Tag != nil {
					assert.NotContains(t, f.Tag.Value, "gorm:", "%s: gorm tag on %v", fset.Position(f.Pos()), f.Names)
				}
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	assert.NotZero(t, structs, "no struct types found; the walk is broken")
}
