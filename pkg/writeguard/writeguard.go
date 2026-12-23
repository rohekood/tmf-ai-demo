// Package writeguard is the source scan behind the "audited writes only under the transaction
// manager" rule (docs/architecture/POSTGRES_STANDARDS.md s.2, GAP-016). Every table of a
// service carries the audit trigger, and only TransactionManager.Run sets app.current_user on
// the transaction, so a write issued on the bare connection is audited as the database login.
// Each service's repositories take their write handle from a WriteTx helper that refuses a
// context without a transaction; this scan, run from a test in the service, fails when a write
// is issued on a handle that skips that helper (a GetTx result or the repository's own db
// field). It is only a test aid: no service imports it from production code.
package writeguard

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Config says what counts as a bare handle and as a write for one service.
type Config struct {
	// WriteMethods are the method names that write (Create, Save, Exec, ExecContext ...).
	WriteMethods []string
	// BareCalls are the function names whose result is a handle that may be outside a
	// transaction (GetTx).
	BareCalls []string
	// BareFields are the struct field names that hold the connection (db).
	BareFields []string
	// ResultMethods are the methods that end a chain with something that is not a handle (gorm's
	// Transaction returns an error): a variable assigned from one is not tainted.
	ResultMethods []string
	// FlagBareArguments also reports a bare handle passed as an argument to a call other than one
	// of BareCalls (helper(ctx, tx) where tx came from GetTx or db): the callee's parameter is
	// not tracked, so the write it makes would go unseen. Turn it on for code that hands handles
	// to helpers; read helpers go in ExemptFuncs.
	FlagBareArguments bool
	// FlagBareReturns reports a function that returns a bare handle (func w(ctx) *gorm.DB {
	// return GetTx(ctx, r.db) }): the commonest way to hide a bypass from the scan is to wrap the
	// handle in a helper and write on the helper's result, which the scan cannot follow. Turn it on
	// for code that has no reason to hand out a bare handle; a read helper goes in ExemptFuncs.
	FlagBareReturns bool
	// ExemptFuncs are function or method names in which writes on a bare handle are accepted
	// without further ado: the documented non-audited exceptions (for example a relay that owns
	// its transaction over a table the audit trigger skips). Keep it empty when possible.
	ExemptFuncs []string
}

func set(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// BareWrites parses Go source and reports every write (a selector of one of cfg.WriteMethods,
// called or not) whose receiver chain starts at a call of one of cfg.BareCalls, at a variable
// assigned from one, or at a struct field of cfg.BareFields: those handles skip WriteTx, so the
// write would not be forced under TransactionManager.Run.
//
// It is a per-function, name-based scan, not dataflow. False negatives (a bad write it cannot
// see): a bare handle passed as an argument or returned from a helper that the scan is not told
// to flag (cfg.FlagBareArguments and cfg.FlagBareReturns report them where they happen: with
// FlagBareReturns on, func w(ctx) *gorm.DB { return GetTx(...) } is reported at its return, so
// w(ctx).Create never gets the chance to hide; a helper that builds its handle from a parameter
// rather than from a bare call or field is still missed), a handle stored in a struct field,
// slice, map or channel, a handle assigned through a multi-value call (a, b := f(r.db)), a
// handle held in an interface-typed variable that does not originate from a bare call or field
// in the same function (var w Writer = r.db; w.Create(m) is flagged), and a write reached
// through reflection. The service's runtime test (every write method refuses a context without a
// transaction) is the backstop for all of these.
//
// False positives (a good write it flags): a name, once tainted, stays tainted for the whole
// function. Reassigning it to a WriteTx handle (q := r.db; q, _ = WriteTx(ctx); q.Create(m)) or
// shadowing it in an inner block (an outer WriteTx q and an inner q := r.db) therefore still
// reports the write on that name. Shadowing can only over-report, never hide a bad write: rename
// the variable instead.
func BareWrites(filename, src string, cfg Config) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	writeMethods, bareCalls, bareFields, exempt := set(cfg.WriteMethods), set(cfg.BareCalls), set(cfg.BareFields), set(cfg.ExemptFuncs)
	resultMethods := set(cfg.ResultMethods)

	isBareCall := func(e ast.Expr) bool {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return false
		}
		switch f := c.Fun.(type) {
		case *ast.Ident:
			return bareCalls[f.Name]
		case *ast.SelectorExpr:
			return bareCalls[f.Sel.Name]
		}
		return false
	}
	// root walks a method chain (a.B().C()) down to its first operand.
	root := func(e ast.Expr) ast.Expr {
		for {
			switch x := e.(type) {
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok || isBareCall(x) {
					return x
				}
				e = sel.X
			case *ast.SelectorExpr:
				if bareFields[x.Sel.Name] {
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
		if !ok || fn.Body == nil || exempt[fn.Name.Name] {
			continue
		}
		// Variables are matched by name within one function, so a read method's `q := GetTx(...)`
		// does not taint a write method's own variable of the same name. A variable is tainted when
		// it is assigned (=, :=) or declared (var) from a chain rooted at a bare call, at a bare
		// field or at an already tainted variable; the loop runs to a fixed point so aliases of
		// aliases (h := r.db; h2 := h) are followed.
		tainted := map[string]bool{}
		isBare := func(e ast.Expr) bool {
			// A field read off a chain (q.First(&m).Error, res.RowsAffected) is a result, not a
			// handle; only the configured bare fields are.
			if s, ok := e.(*ast.SelectorExpr); ok && !bareFields[s.Sel.Name] {
				return false
			}
			if c, ok := e.(*ast.CallExpr); ok {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok && resultMethods[s.Sel.Name] {
					return false
				}
			}
			r := root(e)
			if isBareCall(r) {
				return true
			}
			if s, ok := r.(*ast.SelectorExpr); ok && bareFields[s.Sel.Name] {
				return true
			}
			id, ok := r.(*ast.Ident)
			return ok && tainted[id.Name]
		}
		taint := func(names []*ast.Ident, values []ast.Expr) bool {
			changed := false
			if len(names) != len(values) {
				return false
			}
			for i, v := range values {
				if names[i].Name != "_" && !tainted[names[i].Name] && isBare(v) {
					tainted[names[i].Name] = true
					changed = true
				}
			}
			return changed
		}
		for changed := true; changed; {
			changed = false
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.AssignStmt:
					var names []*ast.Ident
					for _, l := range x.Lhs {
						id, _ := l.(*ast.Ident)
						if id == nil {
							id = ast.NewIdent("_")
						}
						names = append(names, id)
					}
					changed = taint(names, x.Rhs) || changed
				case *ast.ValueSpec:
					changed = taint(x.Names, x.Values) || changed
				}
				return true
			})
		}
		// Any selector of a write method on a bare handle counts, called or not, so a method value
		// (w := r.db.Create) is caught where it is taken.
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if writeMethods[x.Sel.Name] && isBare(x.X) {
					found = append(found, fset.Position(x.Pos()).String()+": "+x.Sel.Name)
				}
			case *ast.ReturnStmt:
				if !cfg.FlagBareReturns {
					return true
				}
				for _, r := range x.Results {
					if isBare(r) {
						found = append(found, fset.Position(r.Pos()).String()+": bare handle returned from a helper")
					}
				}
			case *ast.CallExpr:
				if !cfg.FlagBareArguments || isBareCall(x) {
					return true
				}
				for _, a := range x.Args {
					if isBare(a) {
						found = append(found, fset.Position(a.Pos()).String()+": bare handle passed as an argument")
					}
				}
			}
			return true
		})
	}
	return found, nil
}

// ScanDirs runs BareWrites over the non-test .go files of dirs and returns the findings per
// file. It fails when no file was found, so a moved directory cannot turn the scan into a no-op.
func ScanDirs(cfg Config, dirs ...string) (map[string][]string, error) {
	var files []string
	for _, dir := range dirs {
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			return nil, err
		}
		for _, m := range matches {
			if !strings.HasSuffix(m, "_test.go") {
				files = append(files, m)
			}
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("writeguard: no Go files in %v", dirs)
	}
	sort.Strings(files)
	out := map[string][]string{}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		found, err := BareWrites(f, string(src), cfg)
		if err != nil {
			return nil, err
		}
		if len(found) > 0 {
			out[f] = found
		}
	}
	return out, nil
}
