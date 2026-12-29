// Command erasure-void cancels a mistaken erasure request that is still `committed` (the delete has not
// run): it appends a signed void entry to the erasure journal and marks the request voided, so a
// replay after a restore skips it (docs/architecture/PERSONAL_DATA.md 4.11 item 2). It needs a named
// reason and a second approver, runs under the services' append-only journal credential and is audited:
// the operator's id is the audit user of the change and the reason, operator and approver are kept on
// the completion ledger row. It refuses once the delete has committed. A void is immutable; a wrongly
// voided request is re-issued as a new request.
//
//	erasure-void -request-id <id> -reason "<named reason, no personal data>" -operator <id> -approver <id>
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/dbpool/gormpool"
	kit "tmf/pkg/erasure"
	"tmf/pkg/erasure/s3journal"
	"tmf/services/customer-management/internal/wiring"
)

// Exit codes.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

// seams for the tests.
var (
	openDB      = func(dsn string) (*gorm.DB, error) { return gormpool.Open(gormPostgres.Open(dsn), os.Getenv) }
	openJournal = func(cfg s3journal.Config) (kit.ObjectAppender, error) { return s3journal.New(cfg) }
	exitFn      = os.Exit
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	exitFn(run(context.Background(), os.Args[1:], os.Getenv, os.Stdout))
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) int {
	fs := flag.NewFlagSet("erasure-void", flag.ContinueOnError)
	fs.SetOutput(out)
	requestID := fs.String("request-id", "", "the erasure request to void")
	reason := fs.String("reason", "", "the named reason (no personal data)")
	operator := fs.String("operator", "", "the operator's id, the audit user of this change")
	approver := fs.String("approver", "", "the second approver's id, other than the operator")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	for name, v := range map[string]string{"request-id": *requestID, "reason": *reason, "operator": *operator, "approver": *approver} {
		if strings.TrimSpace(v) == "" {
			_, _ = fmt.Fprintf(out, "erasure-void: -%s is required\n", name)
			return exitUsage
		}
	}

	svc, err := open(getenv)
	if err != nil {
		_, _ = fmt.Fprintln(out, "erasure-void:", err)
		return exitFailed
	}
	switch err := svc.Service.Void(ctx, *requestID, *reason, *operator, *approver); {
	case err == nil:
		_, _ = fmt.Fprintf(out, "request %s voided by %s (approved by %s)\n", *requestID, *operator, *approver)
		return exitOK
	case errors.Is(err, kit.ErrDeleteCommitted):
		_, _ = fmt.Fprintf(out, "erasure-void: refused: the delete of request %s already committed, so it cannot be voided\n", *requestID)
	case errors.Is(err, kit.ErrRequestVoided):
		_, _ = fmt.Fprintf(out, "erasure-void: request %s is already voided\n", *requestID)
	default:
		_, _ = fmt.Fprintln(out, "erasure-void:", err)
	}
	return exitFailed
}

func open(getenv func(string) string) (*wiring.Erasure, error) {
	keys, err := kit.LoadKeys(getenv)
	if err != nil {
		return nil, err
	}
	cfg, err := s3journal.ConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	store, err := openJournal(cfg)
	if err != nil {
		return nil, err
	}
	dsn := getenv("POSTGRES_URL")
	if dsn == "" {
		return nil, errors.New("POSTGRES_URL is required")
	}
	db, err := openDB(dsn)
	if err != nil {
		return nil, fmt.Errorf("connect to the database: %w", err)
	}
	return wiring.NewErasure(db, keys, kit.NewWriter(keys, store), nil, time.Hour), nil
}
