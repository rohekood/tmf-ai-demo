// Command erasure-replay replays the erasure journal after a restore (docs/BACKUP_RESTORE.md s.5 step
// 6, docs/architecture/PERSONAL_DATA.md 4.11 item 4). A restore brings erased customers back and rolls
// back the ledgers that record the erasures; the journal, a write-once bucket outside Postgres, is
// what survived. The command reads it with the READ-ONLY credential (ERASURE_JOURNAL_ACCESS_KEY and
// _SECRET_KEY), skips the voided requests, re-deletes every other journaled customer that reappeared,
// restores the completion-ledger row, publishes evt.customer.deleted through the outbox (the running
// customer-management service relays it) and exits when every expected service confirmed. Run it
// with ingress and the BFF closed; open traffic only after it exits 0.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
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
	exitOK       = 0
	exitFailed   = 1 // the replay did not run to the end, or an expected service never confirmed
	exitUsage    = 2
	exitRejected = 3 // the replay finished but the journal holds objects that were ignored: investigate
)

// seams for the tests.
var (
	openDB       = func(dsn string) (*gorm.DB, error) { return gormpool.Open(gormPostgres.Open(dsn), os.Getenv) }
	openJournal  = func(cfg s3journal.Config) (kit.ObjectReader, error) { return s3journal.New(cfg) }
	exitFn       = os.Exit
	defaultRetry = 5 * time.Second
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	exitFn(run(ctx, os.Args[1:], os.Getenv, os.Stdout))
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) int {
	fs := flag.NewFlagSet("erasure-replay", flag.ContinueOnError)
	fs.SetOutput(out)
	wait := fs.Duration("wait", 30*time.Minute, "how long to wait for every expected service to confirm (0 does not wait)")
	poll := fs.Duration("poll", defaultRetry, "how often to look at the ledger while waiting")
	lost := fs.Bool("ledger-key-lost", false, "ERASURE_LEDGER_KEY is lost: match the journal's customer_ref against the restored customers instead (unsigned; an incident, see PERSONAL_DATA.md 4.11 item 5)")
	acceptRejected := fs.Bool("accept-rejected", false, "exit 0 although the journal holds objects that were ignored (after investigating them)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}

	rc, err := openReplay(getenv, *lost)
	if err != nil {
		_, _ = fmt.Fprintln(out, "erasure-replay:", err)
		return exitFailed
	}

	rejected, ids, skipped, unmatched, err := rc.replay(ctx, *lost)
	if err != nil {
		_, _ = fmt.Fprintln(out, "erasure-replay: replay failed:", err)
		return exitFailed
	}
	_, _ = fmt.Fprintf(out, "replayed %d erasure request(s), skipped %d voided, ignored %d object(s)\n", len(ids), len(skipped), rejected)

	if len(unmatched) > 0 {
		_, _ = fmt.Fprintf(out, "%d journal customer_ref(s) matched no restored customer: erased before the backup, check the other services' restored databases for them (runbook section 6)\n", len(unmatched))
		for _, ref := range unmatched {
			_, _ = fmt.Fprintln(out, "unmatched customer_ref", ref)
		}
	}
	if *wait > 0 && len(ids) > 0 {
		wctx, cancel := context.WithTimeout(ctx, *wait)
		defer cancel()
		missing, err := rc.svc.Service.WaitComplete(wctx, ids, *poll)
		if err != nil {
			_, _ = fmt.Fprintf(out, "erasure-replay: not every expected service confirmed (%s): %v\n", strings.Join(missing, ", "), err)
			return exitFailed
		}
		_, _ = fmt.Fprintln(out, "every expected service confirmed")
	}
	if rejected > 0 && !*acceptRejected {
		_, _ = fmt.Fprintf(out, "erasure-replay: %d journal object(s) were ignored (see the error log): investigate before opening traffic, then run again with -accept-rejected\n", rejected)
		return exitRejected
	}
	return exitOK
}

type replayContext struct {
	svc    *wiring.Erasure
	reader kit.ObjectReader
	keys   *kit.Keys
}

func openReplay(getenv func(string) string, lost bool) (*replayContext, error) {
	var keys *kit.Keys
	var err error
	if lost {
		keys, err = kit.LoadConsumerKeys(getenv)
	} else {
		keys, err = kit.LoadKeys(getenv)
	}
	if err != nil {
		return nil, err
	}
	cfg, err := s3journal.ConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	reader, err := openJournal(cfg)
	if err != nil {
		return nil, err
	}
	dsn := getenv("POSTGRES_URL")
	if dsn == "" {
		return nil, errors.New("POSTGRES_URL is required")
	}
	expected := splitServices(getenv("ERASURE_EXPECTED_SERVICES"))
	if len(expected) == 0 {
		return nil, errors.New("ERASURE_EXPECTED_SERVICES is required")
	}
	db, err := openDB(dsn)
	if err != nil {
		return nil, fmt.Errorf("connect to the database: %w", err)
	}
	// The replay never writes the journal: its credential is read-only, and the service gets no writer.
	svc := wiring.NewErasure(db, keys, readOnlyJournal{}, expected, 7*24*time.Hour)
	return &replayContext{svc: svc, reader: reader, keys: keys}, nil
}

// replay reads the journal and re-erases. It returns how many objects the reader ignored, the ledger
// rows to wait for, the requests skipped as voided and (without the ledger key) the journal refs that
// matched no restored customer.
func (rc *replayContext) replay(ctx context.Context, lost bool) (rejected int, ids, skipped, unmatched []string, err error) {
	if lost {
		ids, skipped, unmatched, err = rc.svc.Service.ReplayWithoutLedgerKey(ctx, rc.reader)
		return 0, ids, skipped, unmatched, err
	}
	set, err := kit.NewReader(rc.keys, rc.reader, nil).Replay(ctx)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	for _, v := range set.Voided {
		skipped = append(skipped, v.RequestID)
	}
	ids, err = rc.svc.Service.ReplayAll(ctx, set)
	return len(set.Rejected), ids, skipped, nil, err
}

// readOnlyJournal is the journal of a command that must never append.
type readOnlyJournal struct{}

var errReadOnly = errors.New("the replay credential is read-only")

func (readOnlyJournal) AppendRequest(context.Context, string, string) (kit.RequestEntry, error) {
	return kit.RequestEntry{}, errReadOnly
}

func (readOnlyJournal) AppendVoid(context.Context, string, string, string, string) (kit.VoidEntry, error) {
	return kit.VoidEntry{}, errReadOnly
}

func splitServices(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
