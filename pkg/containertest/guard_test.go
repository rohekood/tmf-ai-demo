package containertest_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// legacyDirs are the test packages that still start containers with testcontainers directly
// instead of through this package. The list only shrinks: a package that adopts containertest
// must be removed from it (the test below fails while a stale entry remains), and no package
// may be added. The per-module adoption is tracked by the task gap-045b-containertest-adoption.
var legacyDirs = []string{
	"pkg/erasure",
	"pkg/erasure/pgtest",
	"pkg/erasure/s3journal",
	"pkg/rabbitmq",
	"services/account-payment/cmd/server",
	"services/account-payment/internal/adapter/repository",
	"services/account-payment/internal/adapter/worker",
	"services/agreement/cmd/server",
	"services/agreement/internal/adapter/repository",
	"services/appointment/cmd/server",
	"services/appointment/internal/adapter/publisher",
	"services/appointment/internal/adapter/repository",
	"services/appointment/internal/adapter/worker",
	"services/assurance/cmd/server",
	"services/assurance/internal/adapter/publisher",
	"services/assurance/internal/adapter/repository",
	"services/assurance/internal/adapter/worker",
	"services/billing-invoicing/cmd/server",
	"services/billing-invoicing/internal/adapter/publisher",
	"services/billing-invoicing/internal/adapter/repository",
	"services/billing-invoicing/internal/adapter/worker",
	"services/credit-check/cmd/server",
	"services/credit-check/internal/adapter/repository",
	"services/customer-engagement/cmd/server",
	"services/customer-engagement/internal/adapter/repository",
	"services/customer-management/cmd/erasure-replay",
	"services/customer-management/cmd/erasure-void",
	"services/customer-management/cmd/server",
	"services/customer-management/internal/infrastructure/postgres",
	"services/customer-management/internal/transport/http",
	"services/customer-management/internal/transport/rabbitmq",
	"services/customer-management/internal/wiring",
	"services/geo-address/cmd/server",
	"services/geo-address/internal/adapter/peerguard",
	"services/geo-address/internal/adapter/repository",
	"services/order-decomposition/cmd/server",
	"services/order-decomposition/internal/adapter/repository",
	"services/order-decomposition/internal/adapter/worker",
	"services/order-management/cmd/server",
	"services/order-management/internal/adapter/repository",
	"services/order-management/internal/adapter/worker",
	"services/party-management/cmd/server",
	"services/party-management/internal/infrastructure/postgres",
	"services/party-management/internal/infrastructure/rabbitmq",
	"services/party-management/internal/transport/http",
	"services/party-management/internal/transport/rabbitmq",
	"services/pocv/cmd/mock-billing",
	"services/pocv/internal/adapter/handler",
	"services/pocv/internal/adapter/repository",
	"services/pocv/internal/adapter/worker",
	"services/pocv/internal/app",
	"services/pocv/internal/infrastructure/postgres",
	"services/pricing/cmd/server",
	"services/pricing/internal/adapter/repository",
	"services/pricing/internal/adapter/worker",
	"services/product-catalog-management/cmd/server",
	"services/product-catalog-management/internal/adapter/handler",
	"services/product-catalog-management/internal/adapter/publisher",
	"services/product-catalog-management/internal/adapter/repository",
	"services/product-catalog-management/internal/adapter/worker",
	"services/product-configurator/cmd/server",
	"services/product-inventory/cmd/server",
	"services/product-inventory/internal/adapter/repository",
	"services/qualification/cmd/mock-gis",
	"services/qualification/cmd/server",
	"services/qualification/internal/adapter/cache",
	"services/qualification/internal/infrastructure/amqpconn",
	"services/qualification/internal/infrastructure/postgres",
	"services/quote/cmd/server",
	"services/quote/internal/adapter/repository",
	"services/quote/internal/adapter/worker",
	"services/rating/cmd/server",
	"services/rating/internal/adapter/publisher",
	"services/rating/internal/adapter/repository",
	"services/rating/internal/adapter/worker",
	"services/recommendation/cmd/server",
	"services/resource-allocation/cmd/server",
	"services/resource-allocation/internal/adapter/inventory/standin",
	"services/resource-allocation/internal/adapter/publisher",
	"services/resource-allocation/internal/adapter/repository",
	"services/resource-allocation/internal/adapter/worker",
	"services/resource-inventory/cmd/server",
	"services/resource-inventory/internal/adapter/repository",
	"services/self-service/bff/cmd/server",
	"services/self-service/bff/internal/transport/http",
	"services/self-service/bff/internal/transport/rabbitmq",
	"services/service-activation/cmd/server",
	"services/service-activation/internal/adapter/publisher",
	"services/service-activation/internal/adapter/repository",
	"services/service-activation/internal/adapter/worker",
	"services/service-catalog/cmd/server",
	"services/service-catalog/internal/adapter/publisher",
	"services/service-catalog/internal/adapter/repository",
	"services/service-catalog/internal/adapter/worker",
	"services/service-inventory/cmd/server",
	"services/service-ordering/cmd/server",
	"services/service-ordering/internal/adapter/publisher",
	"services/service-ordering/internal/adapter/repository",
	"services/service-ordering/internal/adapter/worker",
	"services/shopping-cart/cmd/server",
	"services/shopping-cart/internal/adapter/repository",
	"services/shopping-cart/internal/adapter/worker",
	"tests/e2e",
}

// startsContainer reports whether the parsed file calls a testcontainers function that starts a
// container: GenericContainer, or Run of the core package or of one of its modules.
func startsContainer(f *ast.File) bool {
	local := map[string]bool{} // local names of the testcontainers imports
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		if !strings.HasPrefix(p, "github.com/testcontainers/testcontainers-go") {
			continue
		}
		name := path.Base(p)
		if name == "testcontainers-go" {
			name = "testcontainers" // the package name of the core module
		}
		if imp.Name != nil {
			name = imp.Name.Name
		}
		local[name] = true
	}
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && local[id.Name] && (sel.Sel.Name == "Run" || sel.Sel.Name == "GenericContainer") {
			found = true
		}
		return !found
	})
	return found
}

// TestOnlyContainertestStartsContainers fails when a test package that is not on the legacy list
// starts a container with testcontainers directly: every container must be started through this
// package, which labels it and registers its cleanup, so no test can start one and forget to
// terminate it. Importing testcontainers for options (wait strategies, env) stays allowed.
func TestOnlyContainertestStartsContainers(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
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
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			return err
		}
		dir, _ := filepath.Rel(root, filepath.Dir(p))
		dir = filepath.ToSlash(dir)
		if dir != "pkg/containertest" && startsContainer(f) {
			found[dir] = true
		}
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, found, "the scan found no container starter: the walk is broken")

	for dir := range found {
		assert.Truef(t, slices.Contains(legacyDirs, dir),
			"%s starts a container with testcontainers directly: use tmf/pkg/containertest (it labels the container and registers its cleanup)", dir)
	}
	for _, dir := range legacyDirs {
		assert.Truef(t, found[dir],
			"%s is on legacyDirs but no longer starts a container directly: remove it from the list", dir)
	}
	assert.True(t, slices.IsSorted(legacyDirs), "keep legacyDirs sorted")
}

func TestStartsContainer(t *testing.T) {
	parse := func(src string) *ast.File {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
		require.NoError(t, err)
		return f
	}
	const head = "package x\nimport (\n\"github.com/testcontainers/testcontainers-go\"\npg \"github.com/testcontainers/testcontainers-go/modules/postgres\"\n\"other\"\n)\n"
	assert.True(t, startsContainer(parse(head+"func f() { testcontainers.GenericContainer() }")))
	assert.True(t, startsContainer(parse(head+"func f() { pg.Run() }")))
	assert.False(t, startsContainer(parse(head+"func f() { testcontainers.WithEnv(nil); other.Run(); pg.WithDatabase(); run() }")))
	assert.False(t, startsContainer(parse("package x\nfunc f() { pg.Run() }")), "Run of a package that is not testcontainers")
}
