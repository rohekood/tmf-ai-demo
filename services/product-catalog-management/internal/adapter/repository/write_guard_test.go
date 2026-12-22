package repository_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
)

// GAP-016 follow-up: every table has the audit trigger and only TransactionManager.Run sets the
// audit user, so a write made on the bare connection is audited as the database login. Two
// guards pin that writes happen under Run: a runtime one (WriteTx refuses a context without a
// transaction, driven below through every write method) and a source scan (no write is issued on
// a handle from GetTx or on the repository's own db, which would bypass WriteTx).

func TestWriteTx_RefusesABareContextAndReturnsTheContextTransaction(t *testing.T) {
	_, err := repository.WriteTx(context.Background())
	assert.ErrorIs(t, err, repository.ErrNoTransaction)

	ctx := txCtx(t, setupTestDB(t))
	tx, err := repository.WriteTx(ctx)
	require.NoError(t, err)
	assert.Same(t, ctx.Value(repository.TxKey), tx)

	var nilTx *struct{}
	_, err = repository.WriteTx(context.WithValue(context.Background(), repository.TxKey, nilTx))
	assert.ErrorIs(t, err, repository.ErrNoTransaction, "a context value of the wrong type is no transaction")
}

// Every repository write and every outbox event, called with a context that has no transaction,
// fails with ErrNoTransaction and leaves no row behind (and so no audit row with the wrong user).
func TestWrites_OutsideRunFailAndWriteNothing(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	pub := publisher.NewOutboxPublisher(db)

	cat := &domain.Catalog{ID: "bare-cat", Name: "x"}
	cg := &domain.Category{ID: "bare-cg", Name: "x"}
	sp := &domain.ProductSpecification{ID: "bare-sp", Name: "x"}
	off := &domain.ProductOffering{ID: "bare-off", Name: "x", LastUpdate: now}
	catRepo, cgRepo := repository.NewCatalogRepo(db), repository.NewCategoryRepo(db)
	spRepo, offRepo := repository.NewProductSpecificationRepo(db), repository.NewProductOfferingRepo(db)

	// Seed one row of each kind under Run so Update and Delete have something to touch.
	require.NoError(t, inTx(db, func(ctx context.Context) error {
		for _, err := range []error{catRepo.Create(ctx, cat), cgRepo.Create(ctx, cg), spRepo.Create(ctx, sp), offRepo.Create(ctx, off)} {
			if err != nil {
				return err
			}
		}
		return nil
	}))
	renamed := "renamed"
	cat.Name, cg.Name, sp.Name, off.Name = renamed, renamed, renamed, renamed

	var outboxBefore int64
	require.NoError(t, db.Table("outbox_events").Count(&outboxBefore).Error)

	writes := map[string]func() error{
		"catalog create":  func() error { return catRepo.Create(ctx, &domain.Catalog{ID: "bare-new", Name: "x"}) },
		"catalog update":  func() error { return catRepo.Update(ctx, cat) },
		"catalog delete":  func() error { return catRepo.Delete(ctx, cat.ID) },
		"category create": func() error { return cgRepo.Create(ctx, &domain.Category{ID: "bare-new", Name: "x"}) },
		"category update": func() error { return cgRepo.Update(ctx, cg) },
		"category delete": func() error { return cgRepo.Delete(ctx, cg.ID) },
		"spec create":     func() error { return spRepo.Create(ctx, &domain.ProductSpecification{ID: "bare-new", Name: "x"}) },
		"spec update":     func() error { return spRepo.Update(ctx, sp) },
		"spec delete":     func() error { return spRepo.Delete(ctx, sp.ID) },
		"offering create": func() error {
			return offRepo.Create(ctx, &domain.ProductOffering{ID: "bare-new", Name: "x", LastUpdate: now})
		},
		"offering update": func() error { return offRepo.Update(ctx, off) },
		"offering delete": func() error { return offRepo.Delete(ctx, off.ID) },
		"outbox event":    func() error { return pub.PublishCatalogDeleted(ctx, domain.CatalogDeletedEvent{ID: "bare-cat"}) },
		"outbox event (2)": func() error {
			return pub.PublishProductOfferingCreated(ctx, domain.ProductOfferingCreatedEvent{ProductOffering: off})
		},
	}
	for name, write := range writes {
		assert.ErrorIs(t, write(), repository.ErrNoTransaction, name)
	}

	var n int64
	for _, table := range []string{"catalogs", "categories", "product_specifications", "product_offerings"} {
		require.NoError(t, db.Table(table).Where("name = ?", renamed).Or("id = ?", "bare-new").Count(&n).Error)
		assert.Zero(t, n, table+": no write may have reached the table")
	}
	require.NoError(t, db.Table("outbox_events").Count(&n).Error)
	assert.Equal(t, outboxBefore, n, "no outbox event may have been stored")
}

// bareWrites parses Go source and reports every write (Create, Save, Update(s), Delete, Exec ...)
// whose receiver chain starts at a GetTx(...) call, at a variable assigned from one, or at a
// struct's db field: those handles skip WriteTx, so the write would not be forced under Run.
func bareWrites(t *testing.T, filename, src string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	require.NoError(t, err)

	writeMethods := map[string]bool{
		"Create": true, "CreateInBatches": true, "Save": true, "Update": true, "Updates": true,
		"UpdateColumn": true, "UpdateColumns": true, "Delete": true, "Exec": true,
	}
	isGetTx := func(e ast.Expr) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		switch f := c.Fun.(type) {
		case *ast.Ident:
			return f.Name == "GetTx"
		case *ast.SelectorExpr:
			return f.Sel.Name == "GetTx"
		}
		return false
	}
	// root walks a method chain (a.B().C()) down to its first operand.
	root := func(e ast.Expr) ast.Expr {
		for {
			switch x := e.(type) {
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok {
					return x
				}
				if isGetTx(x) {
					return x
				}
				e = sel.X
			case *ast.SelectorExpr:
				if x.Sel.Name == "db" {
					return x
				}
				e = x.X
			default:
				return e
			}
		}
	}

	var found []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		// Variables are matched by name within one function, so a read method's `q := GetTx(...)`
		// does not taint a write method's own variable of the same name.
		fromGetTx := map[string]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if as, ok := n.(*ast.AssignStmt); ok && len(as.Lhs) == len(as.Rhs) {
				for i, rhs := range as.Rhs {
					if id, ok := as.Lhs[i].(*ast.Ident); ok && isGetTx(root(rhs)) {
						fromGetTx[id.Name] = true
					}
				}
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || !writeMethods[sel.Sel.Name] {
				return true
			}
			r := root(sel.X)
			bare := isGetTx(r)
			if s, ok := r.(*ast.SelectorExpr); ok && s.Sel.Name == "db" {
				bare = true
			}
			if id, ok := r.(*ast.Ident); ok && fromGetTx[id.Name] {
				bare = true
			}
			if bare {
				found = append(found, fset.Position(call.Pos()).String()+": "+sel.Sel.Name)
			}
			return true
		})
	}
	return found
}

func TestBareWriteScanner_FlagsBypassesAndAllowsTheRightShapes(t *testing.T) {
	const bypasses = `package p
func f(ctx context.Context) {
	GetTx(ctx, r.db).Create(m)
	repository.GetTx(ctx, db).Model(x).Where("a").Updates(m)
	q := GetTx(ctx, r.db)
	q.Delete(x)
	r.db.Save(m)
	r.db.WithContext(ctx).Exec("x")
}`
	assert.Len(t, bareWrites(t, "bypass.go", bypasses), 5)

	const allowed = `package p
func f(ctx context.Context) {
	tx, _ := WriteTx(ctx)
	tx.Create(m)
	tx.Model(x).Where("a").Updates(m)
	GetTx(ctx, r.db).First(&m)
	q := GetTx(ctx, r.db)
	q.Find(&ms)
	r.db.Transaction(fn)
	fn()
}
func g(ctx context.Context) {
	q, _ := WriteTx(ctx)
	q.Create(m)
}`
	assert.Empty(t, bareWrites(t, "allowed.go", allowed))
}

func TestRepositoriesAndPublisherNeverWriteOnTheBareConnection(t *testing.T) {
	var files []string
	for _, dir := range []string{".", "../publisher"} {
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		require.NoError(t, err)
		for _, m := range matches {
			if !strings.HasSuffix(m, "_test.go") {
				files = append(files, m)
			}
		}
	}
	require.NotEmpty(t, files)

	for _, f := range files {
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		assert.Empty(t, bareWrites(t, f, string(src)),
			"%s writes on a handle from GetTx or on db directly: use WriteTx so the write only happens under TransactionManager.Run", f)
	}
}
