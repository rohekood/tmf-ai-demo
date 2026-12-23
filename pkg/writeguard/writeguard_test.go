package writeguard_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/writeguard"
)

var gormCfg = writeguard.Config{
	WriteMethods: []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:    []string{"GetTx"},
	BareFields:   []string{"db"},
}

func scan(t *testing.T, cfg writeguard.Config, src string) []string {
	t.Helper()
	found, err := writeguard.BareWrites("x.go", src, cfg)
	require.NoError(t, err)
	return found
}

func TestBareWrites_FlagsBypassesAndAllowsTheRightShapes(t *testing.T) {
	const bypasses = `package p
func f(ctx context.Context) {
	GetTx(ctx, r.db).Create(m)
	repository.GetTx(ctx, db).Model(x).Where("a").Updates(m)
	q := GetTx(ctx, r.db)
	q.Delete(x)
	r.db.Save(m)
	r.db.WithContext(ctx).Exec("x")
}
func alias(ctx context.Context) {
	h := r.db
	h.Create(m)
}
func aliasChain(ctx context.Context) {
	h := r.db.WithContext(ctx)
	h2 := h
	h2.Model(x).Updates(m)
}
func assigned(ctx context.Context) {
	var h *gorm.DB
	h = r.db
	h.Save(m)
}
func declared(ctx context.Context) {
	var q = GetTx(ctx, r.db)
	q.Delete(x)
}
func declaredAlias(ctx context.Context) {
	var h, k = r.db, 1
	_ = k
	h.Exec("x")
}
func methodValue(ctx context.Context) {
	w := r.db.Create
	w(m)
}
func methodValueOnAlias(ctx context.Context) {
	h := GetTx(ctx, r.db)
	del := h.Delete
	del(x)
}`
	// One finding per bad write: 5 direct, then one in each of the 7 functions after them.
	assert.Len(t, scan(t, gormCfg, bypasses), 12)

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
	x.y.z().Create(m)
	(func() *gorm.DB { return nil })().Create(m)
}
func g(ctx context.Context) {
	q, _ := WriteTx(ctx)
	q.Create(m)
}
func h(ctx context.Context) {
	var q = WriteTx
	var n, _ = WriteTx(ctx)
	n.Create(m)
	_ = q
	h := r.db
	h.First(&m)
	var v = GetTx(ctx, r.db)
	v.Find(&ms)
	a, _ := f(), 1
	a.Create(m)
	r.items[0] = 1
}
func decl()`
	assert.Empty(t, scan(t, gormCfg, allowed))

	// Taint is by name and never cleared: reassigning a tainted name to a WriteTx handle, or
	// shadowing it in an inner block, over-reports (one finding each) but never hides a bad write.
	const overReports = `package p
func reassigned(ctx context.Context) {
	q := r.db
	q.First(&m)
	q, _ = WriteTx(ctx)
	q.Create(m)
}
func shadowed(ctx context.Context) {
	q, _ := WriteTx(ctx)
	{
		q := r.db
		q.First(&m)
	}
	q.Create(m)
}`
	assert.Len(t, scan(t, gormCfg, overReports), 2)
}

func TestBareWrites_ExemptFuncsAreSkippedAndOthersStillScanned(t *testing.T) {
	cfg := gormCfg
	cfg.ExemptFuncs = []string{"Relay"}
	const src = `package p
func (r *R) Relay() { r.db.Save(m) }
func (r *R) Other() { r.db.Save(m) }`
	assert.Len(t, scan(t, cfg, src), 1)
	assert.Len(t, scan(t, gormCfg, src), 2)
}

func TestBareWrites_FlagBareArguments(t *testing.T) {
	cfg := gormCfg
	cfg.FlagBareArguments = true
	const src = `package p
func f(ctx context.Context) {
	tx := GetTx(ctx, r.db)
	helper(ctx, tx)
	helper(ctx, r.db)
	helper(ctx, 1)
	GetTx(ctx, r.db)
	w, _ := WriteTx(ctx)
	helper(ctx, w)
}`
	assert.Len(t, scan(t, cfg, src), 2, "the two bare handles passed to helper; GetTx's own arguments and WriteTx handles are fine")
	assert.Empty(t, scan(t, gormCfg, src), "off by default")

	// A result read off a chain (.Error, .RowsAffected) is no handle, so it is no argument finding.
	const results = `package p
func f(ctx context.Context) {
	err := r.db.WithContext(ctx).First(&m).Error
	log(err)
	res := GetTx(ctx, r.db).First(&m)
	log(res.RowsAffected, res.Error)
}`
	assert.Empty(t, scan(t, cfg, results))
}

func TestBareWrites_FlagBareReturns(t *testing.T) {
	cfg := gormCfg
	cfg.FlagBareReturns = true
	const src = `package p
func direct(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func field() *gorm.DB { return r.db }
func chained(ctx context.Context) *gorm.DB { return r.db.WithContext(ctx).Session(s) }
func aliased(ctx context.Context) *gorm.DB {
	h := GetTx(ctx, r.db)
	return h
}
func multi(ctx context.Context) (*gorm.DB, error) { return r.db, nil }
func good(ctx context.Context) (*gorm.DB, error) { return WriteTx(ctx) }
func result(ctx context.Context) error { return r.db.First(&m).Error }
func other() int { return 1 }
func GetTx(ctx context.Context, d *gorm.DB) *gorm.DB { return d.WithContext(ctx) }`
	assert.Len(t, scan(t, cfg, src), 5, "the five helpers that return a bare handle; WriteTx, a result, a non-handle and GetTx itself are fine")
	assert.Empty(t, scan(t, gormCfg, src), "off by default")

	// A helper that hides the bad write behind its own return is reported, wherever it is used.
	const hidden = `package p
func w(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func f(ctx context.Context) { w(ctx).Create(m) }`
	assert.Len(t, scan(t, cfg, hidden), 1)
	assert.Empty(t, scan(t, gormCfg, hidden), "without the rule the write on the helper's result goes unseen")

	cfg.ExemptFuncs = []string{"w"}
	assert.Empty(t, scan(t, cfg, hidden))
}

func TestBareWrites_ResultMethodsDoNotTaint(t *testing.T) {
	const src = `package p
func f(ctx context.Context) error {
	err := GetTx(ctx, r.db).Transaction(fn)
	helper(err)
	return err
}`
	cfg := gormCfg
	cfg.FlagBareArguments = true
	assert.Len(t, scan(t, cfg, src), 1, "without ResultMethods the error is taken for a handle")
	cfg.ResultMethods = []string{"Transaction"}
	assert.Empty(t, scan(t, cfg, src))
}

func TestBareWrites_ReportsASyntaxError(t *testing.T) {
	_, err := writeguard.BareWrites("bad.go", "package", gormCfg)
	assert.Error(t, err)
}

func TestScanDirs(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) { require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600)) }
	write("good.go", "package p\nfunc f() { tx.Create(m) }\n")
	write("bad.go", "package p\nfunc f() { r.db.Create(m) }\n")
	write("skipped_test.go", "package p\nfunc f() { r.db.Create(m) }\n")

	got, err := writeguard.ScanDirs(gormCfg, dir)
	require.NoError(t, err)
	require.Len(t, got, 1, "only the non-test file with a bare write is reported")
	assert.Contains(t, got, filepath.Join(dir, "bad.go"))

	_, err = writeguard.ScanDirs(gormCfg, t.TempDir())
	assert.ErrorContains(t, err, "no Go files")

	_, err = writeguard.ScanDirs(gormCfg, "[")
	assert.Error(t, err, "a malformed glob pattern is an error")

	write("broken.go", "package")
	_, err = writeguard.ScanDirs(gormCfg, dir)
	assert.Error(t, err)

	unreadable := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(unreadable, "dir.go"), 0o700))
	_, err = writeguard.ScanDirs(gormCfg, unreadable)
	assert.Error(t, err, "a file that cannot be read is an error, not a silent pass")
}
