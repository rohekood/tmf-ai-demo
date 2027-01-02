package repository

import (
	"context"
	"database/sql"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source"
)

// SetNewSource swaps the migration source and returns the function that restores it.
func SetNewSource(f func() (source.Driver, error)) (restore func()) {
	old := newSource
	newSource = f
	return func() { newSource = old }
}

// Steps runs n migrations (negative n: that many down) against the database at dsn.
func Steps(dsn string, n int) error {
	src, err := newSource()
	if err != nil {
		return err
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, dsn)
	if err != nil {
		return err
	}
	defer func() { _, _ = m.Close() }()
	return m.Steps(n)
}

// failingTx turns the statements that contain needle into a failure (a division by zero from the
// database itself) and, when commitErr is set, makes Commit fail: the erase's rollback paths.
type failingTx struct {
	eraseTx
	needle    string
	commitErr error
}

func (f failingTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if f.needle != "" && strings.Contains(query, f.needle) {
		query, args = `SELECT 1/0`, nil
	}
	return f.eraseTx.ExecContext(ctx, query, args...)
}

func (f failingTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if f.needle != "" && strings.Contains(query, f.needle) {
		query, args = `SELECT 1/0`, nil
	}
	return f.eraseTx.QueryRowContext(ctx, query, args...)
}

func (f failingTx) Commit() error {
	if f.commitErr != nil {
		_ = f.Rollback()
		return f.commitErr
	}
	return f.eraseTx.Commit()
}

// FailOn makes the eraser's statements that contain needle fail.
func (e *Eraser) FailOn(db *sql.DB, needle string) {
	e.begin = func(ctx context.Context) (eraseTx, error) {
		tx, err := db.BeginTx(ctx, nil)
		return failingTx{eraseTx: tx, needle: needle}, err
	}
}

// FailCommit makes the eraser's commit fail with err.
func (e *Eraser) FailCommit(db *sql.DB, err error) {
	e.begin = func(ctx context.Context) (eraseTx, error) {
		tx, berr := db.BeginTx(ctx, nil)
		return failingTx{eraseTx: tx, commitErr: err}, berr
	}
}

// FailBegin makes the eraser unable to open its transaction.
func (e *Eraser) FailBegin(err error) {
	e.begin = func(context.Context) (eraseTx, error) { return nil, err }
}
