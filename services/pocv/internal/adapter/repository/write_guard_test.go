package repository

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tmf/pkg/writeguard"
	"tmf/services/pocv/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// GAP-016 follow-up: every table has the audit trigger and only TransactionManager.Run/RunAs sets
// the audit user, so a write made on the bare connection is audited as the database login. Two
// guards pin that writes happen under Run: a runtime one (WriteTx refuses a context without a
// transaction, driven below through every write method) and a source scan (no write is issued on
// a handle from GetTx or on a db field, which would bypass WriteTx).

func TestWriteTx_RefusesABareContextAndReturnsTheContextTransaction(t *testing.T) {
	_, err := WriteTx(context.Background())
	assert.ErrorIs(t, err, ErrNoTransaction)

	db := setupTestDB(t)
	tx := db.Begin()
	defer tx.Rollback()
	got, err := WriteTx(WithTx(context.Background(), tx))
	require.NoError(t, err)
	assert.Same(t, tx, got)

	var nilTx *gorm.DB
	_, err = WriteTx(WithTx(context.Background(), nilTx))
	assert.ErrorIs(t, err, ErrNoTransaction, "a nil transaction in the context is no transaction")
}

// Every repository write, called with a context that has no transaction, fails with
// ErrNoTransaction and leaves no row behind (and so no audit row with the wrong user).
func TestWrites_OutsideRunFailAndWriteNothing(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()

	saga := auditedSaga()
	require.NoError(t, inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, nil) }))
	// The in-memory database is shared with other tests, so compare with what was there before.
	var sagasBefore, aliasesBefore, outboxBefore int64
	require.NoError(t, db.Model(&SagaTable{}).Count(&sagasBefore).Error)
	require.NoError(t, db.Model(&SagaAliasTable{}).Count(&aliasesBefore).Error)
	require.NoError(t, db.Model(&OutboxTable{}).Count(&outboxBefore).Error)

	event := []domain.OutboxEvent{{ID: "bare-evt", Topic: "t", Payload: []byte(`{}`)}}
	renamed := auditedSaga()
	renamed.ID = saga.ID
	renamed.CartID = "renamed-cart"

	writes := map[string]func() error{
		"create":               func() error { return repo.Create(ctx, auditedSaga(), nil) },
		"create with an event": func() error { return repo.Create(ctx, auditedSaga(), event) },
		"update":               func() error { return repo.Update(ctx, renamed, nil) },
		"update with an event": func() error { return repo.Update(ctx, renamed, event) },
		"create alias":         func() error { return repo.CreateAlias(ctx, "bare-alias", saga.ID) },
	}
	for name, write := range writes {
		assert.ErrorIs(t, write(), ErrNoTransaction, name)
	}

	var n int64
	require.NoError(t, db.Model(&SagaTable{}).Count(&n).Error)
	assert.Equal(t, sagasBefore, n, "no saga may have been stored")
	require.NoError(t, db.Model(&SagaTable{}).Where("cart_id = ?", "renamed-cart").Count(&n).Error)
	assert.Zero(t, n, "no update may have reached the table")
	require.NoError(t, db.Model(&SagaAliasTable{}).Count(&n).Error)
	assert.Equal(t, aliasesBefore, n, "no alias may have been stored")
	require.NoError(t, db.Model(&OutboxTable{}).Count(&n).Error)
	assert.Equal(t, outboxBefore, n, "no outbox event may have been stored")
}

// writeGuardConfig is the scan configuration of this service: its repository and its outbox
// worker take their write handle from WriteTx.
var writeGuardConfig = writeguard.Config{
	WriteMethods: []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:    []string{"GetTx", "getDB"},
	BareFields:   []string{"db"},
	// ListStalePendingIDs hands its (read-only) handle to the query builder it shares with the
	// EXPLAIN test.
	FlagBareArguments: true,
	// A helper that returns a handle from GetTx or db would hide a bad write behind its own result
	// (helper(ctx).Create), which the scan cannot follow, so no function may return one.
	FlagBareReturns: true,
	// RunAs returns the error of db.Transaction, not a handle.
	ResultMethods: []string{"Transaction"},
	// getDB is the one legitimate handle-returning helper: it is documented as reads only
	// (writes take WriteTx), and BareCalls makes every use of it (getDB(ctx).Create) a finding, so
	// a write through it is still caught at the call site. ListStalePendingIDs: see above.
	ExemptFuncs: []string{"ListStalePendingIDs", "getDB"},
}

func TestRepositoryAndWorkerNeverWriteOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".", "../worker")
	require.NoError(t, err)
	assert.Empty(t, found,
		"these files write on a handle from GetTx/getDB or on db directly: use WriteTx so the write only happens under TransactionManager.Run")
}

// Pins that this service's scan configuration reports a helper returning a GetTx handle
// (FlagBareReturns): turning the option off would leave the guard silently weaker.
func TestWriteGuardConfig_ReportsABareHandleReturnedFromAHelper(t *testing.T) {
	const helper = `package p
func writer(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func f(ctx context.Context) { writer(ctx).Create(m) }`
	found, err := writeguard.BareWrites("helper.go", helper, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a helper returning a GetTx handle must be reported")
}

// ExemptFuncs skips the whole body of any function named getDB, in every file the scan reads, so
// a write added inside one would not be reported (only call sites are). This parses every
// non-test file of the scanned directories, requires exactly one getDB declaration among them, on
// *SagaRepository, and pins its body to exactly `return GetTx(ctx, r.db)`: a second getDB (other
// file or other type) or any other statement, including a write, fails here.
func TestGetDB_IsDeclaredOnceAndItsBodyIsExactlyTheGetTxReturn(t *testing.T) {
	fset := token.NewFileSet()
	var decls []*ast.FuncDecl
	for _, dir := range []string{".", "../worker"} {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
			require.NoError(t, err)
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "getDB" {
					decls = append(decls, fn)
				}
			}
		}
	}
	require.Len(t, decls, 1, "getDB is exempt from the write scan by name, so exactly one may be declared in the scanned packages")
	fn := decls[0]

	require.NotNil(t, fn.Recv, "getDB must be a method")
	require.Len(t, fn.Recv.List, 1)
	var recv bytes.Buffer
	require.NoError(t, printer.Fprint(&recv, fset, fn.Recv.List[0].Type))
	assert.Equal(t, "*SagaRepository", recv.String(), "getDB must be declared on *SagaRepository")

	require.NotNil(t, fn.Body)
	require.Len(t, fn.Body.List, 1, "getDB must hold a single statement")
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	require.True(t, ok, "getDB's statement must be a return")
	require.Len(t, ret.Results, 1)

	var buf bytes.Buffer
	require.NoError(t, printer.Fprint(&buf, fset, ret.Results[0]))
	assert.Equal(t, "GetTx(ctx, r.db)", buf.String(), "getDB is exempt from the write scan, so it may only return the GetTx handle")
}
