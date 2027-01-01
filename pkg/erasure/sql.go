package erasure

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"
)

//go:embed sql/*
var sqlFiles embed.FS

// TerminalOutboxStatus is the never-relayed status of a scrubbed outbox row (PERSONAL_DATA.md 4.9):
// DEAD, which most services' relays already have and the others add with OutboxStatusMigration.
const TerminalOutboxStatus = "DEAD"

// Statements of the tombstone ledger (4.5). Parameter $1 is the customer_ref.
const (
	// LedgerInsertSQL records the erase; a rerun does nothing.
	LedgerInsertSQL = `INSERT INTO erased_customers (customer_ref) VALUES ($1) ON CONFLICT (customer_ref) DO NOTHING`
	// LedgerCheckSQL is true when the customer is erased: consumers of evt.customer.created, updated
	// and stateChange run it first and acknowledge without writing when it is true.
	LedgerCheckSQL = `SELECT EXISTS (SELECT 1 FROM erased_customers WHERE customer_ref = $1)`
	// LedgerPruneSQL deletes the ledger rows past their retention; $1 is IntervalArg of the
	// retention, which is at least the backup retention plus 30 days and never under 90 days.
	LedgerPruneSQL = `DELETE FROM erased_customers WHERE erased_at < now() - $1::interval`
	// AuditRedactSQL runs the audit redaction in the erase transaction (after the data change);
	// $1 is the customer id, $2 the tombstone id; it returns the rows redacted.
	AuditRedactSQL = `SELECT audit.redact_subject($1, $2)`
)

var (
	identPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	statusPattern = regexp.MustCompile(`^[A-Z_]{1,32}$`)
)

func checkStatuses(statuses []string) error {
	for _, s := range statuses {
		if !statusPattern.MatchString(s) {
			return fmt.Errorf("erasure sql: outbox status %q is not upper case letters", s)
		}
	}
	return nil
}

// IntervalArg formats a retention as the text parameter the statements cast with ::interval.
func IntervalArg(d time.Duration) string {
	return fmt.Sprintf("%d seconds", int64(d.Seconds()))
}

// LedgerMigration returns the up and down migration of the tombstone ledger table.
func LedgerMigration() (up, down string) {
	return readSQL("sql/erased_customers.up.sql"), readSQL("sql/erased_customers.down.sql")
}

func readSQL(name string) string {
	b, _ := sqlFiles.ReadFile(name) // the files are embedded: a missing name is a build-time mistake caught by the tests
	return string(b)
}

func render(name string, data any) string {
	var out bytes.Buffer
	// The templates are embedded and parsed by the tests, so a parse or execute failure is a
	// programming error; the data holds only validated identifiers and fixed literals.
	_ = template.Must(template.New(name).Parse(readSQL("sql/"+name))).Execute(&out, data)
	return out.String()
}

func checkIdent(what, v string) error {
	if !identPattern.MatchString(v) {
		return fmt.Errorf("erasure sql: %s %q is not a plain SQL identifier", what, v)
	}
	return nil
}

func quoteList(values []string) string {
	q := make([]string, len(values))
	for i, v := range values {
		q[i] = "'" + v + "'"
	}
	return strings.Join(q, ", ")
}

// AuditTable is the whitelist of one audited table.
type AuditTable struct {
	// Name is the table_name as recorded in audit.logged_actions. A table dropped since is listed
	// by its name too.
	Name string
	// IDKeys are the keys of the row that hold the subject's id: customer_id by default, id for the
	// customers and customer_tiers tables. Rows are found by them, and they are kept (as the
	// tombstone id) in the redacted row.
	IDKeys []string
	// Keep are the non-personal keys kept in the redacted row: ids, state, amounts, timestamps.
	Keep []string
}

// AuditRedactConfig configures AuditRedactMigration.
type AuditRedactConfig struct {
	// AppRole is the role the service connects as: it gets EXECUTE on audit.redact_subject and USAGE
	// on the audit schema, nothing on the audit table.
	AppRole string
	// Tables are the whitelists. A table not listed is matched by customer_id and keeps no key.
	Tables []AuditTable
	// PseudonymiseActor opts in to rewriting audit.user_name (PERSONAL_DATA.md 4.8): a user_name
	// equal to the subject becomes the tombstone id, on every audit row. It is off by default and
	// then the rendered migration is byte-identical to the one before the option existed, so a
	// service that has applied that migration keeps matching the template. A service turns it on
	// with a new migration that re-renders audit.redact_subject.
	PseudonymiseActor bool
	// IndexedLookup renders audit.redact_subject so that it finds the subject's rows through the
	// indexes of AuditRedactIndexMigrations instead of reading every audit row. It is off by
	// default and then the rendered migration is byte-identical to the one before the option
	// existed. A service turns it on with a new migration that re-renders the function, applied
	// after the index migrations (the function is correct without the indexes, only slow).
	IndexedLookup bool
}

// AuditRedactMigration renders the migration that creates audit.redact_subject (SECURITY DEFINER,
// with a per-table key whitelist) and its helper, from the one template every service uses.
func AuditRedactMigration(cfg AuditRedactConfig) (up, down string, err error) {
	if err := checkIdent("app role", cfg.AppRole); err != nil {
		return "", "", err
	}
	tables := map[string]map[string][]string{}
	for _, t := range cfg.Tables {
		if err := checkIdent("audit table", t.Name); err != nil {
			return "", "", err
		}
		if _, dup := tables[t.Name]; dup {
			return "", "", fmt.Errorf("erasure sql: audit table %q is listed twice", t.Name)
		}
		idKeys := t.IDKeys
		if len(idKeys) == 0 {
			idKeys = []string{"customer_id"}
		}
		for _, k := range append(append([]string{}, idKeys...), t.Keep...) {
			if err := checkIdent("audit key of "+t.Name, k); err != nil {
				return "", "", err
			}
		}
		keep := t.Keep
		if keep == nil {
			keep = []string{}
		}
		tables[t.Name] = map[string][]string{"id_keys": idKeys, "keep": keep}
	}
	cfgJSON, _ := json.Marshal(tables) // strings and slices only
	candidate := ""
	if cfg.IndexedLookup {
		candidate = auditCandidate(auditLookupKeys(cfg.Tables), cfg.PseudonymiseActor, "p_subject")
	}
	up = render("audit_redact.up.sql.tmpl", map[string]any{
		"ConfigJSON": string(cfgJSON), "AppRole": cfg.AppRole, "PseudonymiseActor": cfg.PseudonymiseActor, "Candidate": candidate,
	})
	return up, readSQL("sql/audit_redact.down.sql"), nil
}

// OutboxStatusConfig configures OutboxStatusMigration.
type OutboxStatusConfig struct {
	Table        string   // default outbox_events
	StatusColumn string   // default status
	Statuses     []string // every status the table may hold after the migration, including TerminalOutboxStatus
	// PreviousStatuses is the status list of the constraint the service has today, without
	// TerminalOutboxStatus. The down migration restores it. Required.
	PreviousStatuses []string
	// ExistingConstraint is the name of the CHECK constraint the service has today on the status
	// column; the up migration drops it, since it would reject DEAD, and the down migration
	// recreates it. Default <table>_<column>_check, which is what Postgres names an inline column
	// CHECK. A service whose constraint has another name must set it: look it up with
	// \d <table> or pg_constraint before writing the migration.
	ExistingConstraint string
}

func (c OutboxStatusConfig) defaults() OutboxStatusConfig {
	if c.Table == "" {
		c.Table = "outbox_events"
	}
	if c.StatusColumn == "" {
		c.StatusColumn = "status"
	}
	if c.ExistingConstraint == "" {
		c.ExistingConstraint = c.Table + "_" + c.StatusColumn + "_check"
	}
	return c
}

// OutboxStatusSQL is the set of migrations OutboxStatusMigration renders. They are two migrations,
// not one, so the scan of VALIDATE runs in a transaction of its own: apply Up, then Validate. Roll
// back with ValidateDown, then Down.
type OutboxStatusSQL struct {
	Up           string // drops the existing constraint, adds <table>_<column>_check NOT VALID
	Validate     string // validates it against the existing rows
	ValidateDown string // nothing to undo
	Down         string // drops the new constraint, restores the previous one
}

// OutboxStatusMigration renders the migrations that let a service whose relay has only PENDING,
// PUBLISHED and FAILED hold the terminal status DEAD (a CHECK constraint listing every status). The
// relay must not select it. See OutboxStatusConfig for the previous list and constraint name.
func OutboxStatusMigration(cfg OutboxStatusConfig) (OutboxStatusSQL, error) {
	cfg = cfg.defaults()
	if err := errors.Join(
		checkIdent("outbox table", cfg.Table), checkIdent("status column", cfg.StatusColumn),
		checkIdent("existing constraint", cfg.ExistingConstraint),
	); err != nil {
		return OutboxStatusSQL{}, err
	}
	if err := errors.Join(checkStatuses(cfg.Statuses), checkStatuses(cfg.PreviousStatuses)); err != nil {
		return OutboxStatusSQL{}, err
	}
	if !slices.Contains(cfg.Statuses, TerminalOutboxStatus) {
		return OutboxStatusSQL{}, fmt.Errorf("erasure sql: outbox statuses must include %s", TerminalOutboxStatus)
	}
	if len(cfg.PreviousStatuses) == 0 {
		return OutboxStatusSQL{}, errors.New("erasure sql: the previous outbox statuses are required, the down migration restores them")
	}
	if slices.Contains(cfg.PreviousStatuses, TerminalOutboxStatus) {
		return OutboxStatusSQL{}, fmt.Errorf("erasure sql: the previous outbox statuses already include %s: the service needs no migration", TerminalOutboxStatus)
	}
	data := map[string]string{
		"Table": cfg.Table, "StatusColumn": cfg.StatusColumn, "Terminal": TerminalOutboxStatus,
		"StatusList": quoteList(cfg.Statuses), "PreviousList": quoteList(cfg.PreviousStatuses),
		"Existing": cfg.ExistingConstraint, "Constraint": cfg.Table + "_" + cfg.StatusColumn + "_check",
	}
	return OutboxStatusSQL{
		Up:           render("outbox_status.up.sql.tmpl", data),
		Validate:     render("outbox_status.validate.up.sql.tmpl", data),
		ValidateDown: readSQL("sql/outbox_status.validate.down.sql"),
		Down:         render("outbox_status.down.sql.tmpl", data),
	}, nil
}

// OutboxScrubConfig configures OutboxScrubStatement.
type OutboxScrubConfig struct {
	Table         string   // default outbox_events
	PayloadColumn string   // default payload (a jsonb column)
	StatusColumn  string   // default status
	CreatedColumn string   // default created_at
	Relayable     []string // statuses the relay selects; default PENDING and FAILED
	// Match is a SQL boolean expression, over the table's columns, that is true for the rows that
	// name the customer; $1 is the customer id. For example payload->>'id' = $1.
	Match string
	// Keep is an optional SQL boolean expression true for the rows never scrubbed, the
	// evt.customer.deleted row: for example routing_key = 'evt.customer.deleted'.
	Keep string
}

// OutboxScrubStatement renders the statement that scrubs the outbox rows of one customer in the
// erase transaction (arguments: $1 customer id, $2 IntervalArg of the pruner's retention). Match
// and Keep are code, never input: they are written into the statement as they are.
func OutboxScrubStatement(cfg OutboxScrubConfig) (string, error) {
	for _, d := range []struct {
		v *string
		d string
	}{{&cfg.Table, "outbox_events"}, {&cfg.PayloadColumn, "payload"}, {&cfg.StatusColumn, "status"}, {&cfg.CreatedColumn, "created_at"}} {
		if *d.v == "" {
			*d.v = d.d
		}
		if err := checkIdent("outbox name", *d.v); err != nil {
			return "", err
		}
	}
	if !strings.Contains(cfg.Match, "$1") {
		return "", errors.New("erasure sql: the outbox Match expression must use $1, the customer id")
	}
	if cfg.Relayable == nil {
		cfg.Relayable = []string{"PENDING", "FAILED"}
	}
	if err := checkStatuses(cfg.Relayable); err != nil {
		return "", err
	}
	if cfg.Keep == "" {
		cfg.Keep = "false"
	}
	return render("outbox_scrub.sql.tmpl", map[string]string{
		"Table": cfg.Table, "PayloadColumn": cfg.PayloadColumn, "StatusColumn": cfg.StatusColumn,
		"CreatedColumn": cfg.CreatedColumn, "Match": cfg.Match, "Keep": cfg.Keep,
		"RelayableList": quoteList(cfg.Relayable), "Terminal": TerminalOutboxStatus,
	}), nil
}

// auditLookupKeys is the sorted set of keys the indexes cover: every id key of a listed table, and
// customer_id, the key of a table nobody listed.
func auditLookupKeys(tables []AuditTable) []string {
	set := map[string]bool{"customer_id": true}
	for _, t := range tables {
		for _, k := range t.IDKeys {
			set[k] = true
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// auditCandidate is the OR of equality tests on the indexed expressions (and on user_name when the
// actor is pseudonymised) that picks the candidate rows; subject is the SQL of the subject id.
func auditCandidate(keys []string, actor bool, subject string) string {
	var tests []string
	for _, k := range keys {
		tests = append(tests,
			"a.original_data ->> '"+k+"' = "+subject,
			"a.new_data ->> '"+k+"' = "+subject)
	}
	if actor {
		tests = append(tests, "a.user_name = "+subject)
	}
	return strings.Join(tests, " OR ")
}

// AuditIndexMigration is one index migration: a file of its own, holding one statement, because
// CREATE INDEX CONCURRENTLY cannot run in a transaction (MIGRATIONS.md section 3).
type AuditIndexMigration struct {
	Name string // the index name, and a good file name suffix
	Up   string
	Down string
}

// AuditRedactIndexMigrations renders the indexes that let audit.redact_subject find a subject's rows
// without reading the audit table: one expression index per id key and data column, (original_data ->> key)
// and (new_data ->> key), and with PseudonymiseActor one on user_name. Each is its own migration
// file with a single statement, CREATE INDEX CONCURRENTLY IF NOT EXISTS (it blocks no write) and, for the
// down file, DROP INDEX CONCURRENTLY IF EXISTS. The files add indexes only, so the previous release still
// works. A build that fails leaves an INVALID index that IF NOT EXISTS would skip: drop it by hand, then
// rerun. Write one file per entry, in the order returned, before the migration that sets IndexedLookup.
func AuditRedactIndexMigrations(cfg AuditRedactConfig) ([]AuditIndexMigration, error) {
	// The same validation and key defaults as AuditRedactMigration.
	if _, _, err := AuditRedactMigration(cfg); err != nil {
		return nil, err
	}
	var out []AuditIndexMigration
	add := func(name, expr, what string) {
		out = append(out, AuditIndexMigration{
			Name: name,
			Up: "-- Audit redaction lookup (PERSONAL_DATA.md 4.8): " + what + ", so audit.redact_subject does not read every audit row.\n" +
				"-- One statement, no transaction: CONCURRENTLY blocks no write. Generated by erasure.AuditRedactIndexMigrations.\n" +
				"CREATE INDEX CONCURRENTLY IF NOT EXISTS " + name + " ON audit.logged_actions (" + expr + ");\n",
			Down: "-- Drops an index only: no data is lost. Generated by erasure.AuditRedactIndexMigrations.\n" +
				"DROP INDEX CONCURRENTLY IF EXISTS audit." + name + ";\n",
		})
	}
	for _, k := range auditLookupKeys(cfg.Tables) {
		add("audit_redact_original_"+k, "(original_data ->> '"+k+"')", "finds a row by its old "+k)
		add("audit_redact_new_"+k, "(new_data ->> '"+k+"')", "finds a row by its new "+k)
	}
	if cfg.PseudonymiseActor {
		add("audit_redact_user_name", "user_name", "finds a row by its actor name")
	}
	return out, nil
}

// AuditRedactProbeSQL is the statement that selects the candidate rows of audit.redact_subject as the
// function does with IndexedLookup ($1 is the subject id). It is built by the same code as the function,
// so the query-plan test that runs EXPLAIN on it tests the function's access path.
func AuditRedactProbeSQL(cfg AuditRedactConfig) (string, error) {
	if _, _, err := AuditRedactMigration(cfg); err != nil {
		return "", err
	}
	return "SELECT a.ctid FROM audit.logged_actions AS a WHERE " + auditCandidate(auditLookupKeys(cfg.Tables), cfg.PseudonymiseActor, "$1::text"), nil
}
