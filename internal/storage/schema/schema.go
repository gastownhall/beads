package schema

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/storage/dberrors"
	"golang.org/x/term"
)

// stderr is the writer for migration progress messages. Defaults to os.Stderr
// when stderr is a terminal so humans see progress, and to io.Discard otherwise
// so the lines don't pollute machine-parsed output (tests, CI, piped callers).
// Overridable in tests.
var stderr io.Writer = defaultStderr()

func defaultStderr() io.Writer {
	if term.IsTerminal(int(os.Stderr.Fd())) {
		return os.Stderr
	}
	return io.Discard
}

// watchdogStderr is where the migration watchdog's WARN lines go. Unlike
// stderr it is deliberately NOT terminal-gated: bd serve, systemd, CI and any
// piped invocation are all non-tty, and they are exactly the cases where a
// migration that has been running for twenty minutes needs to be visible.
// Routing it through stderr would make the warning io.Discard precisely there.
//
// This matches how this package already emits operator warnings that must not
// be swallowed (remote_migrate_gate.go, smart_remote_migrate_gate.go, and the
// skew notices in this file all write to os.Stderr directly); stderr remains
// for the routine per-migration progress lines it was introduced for.
// Overridable in tests.
var watchdogStderr io.Writer = os.Stderr

const largeRigThreshold = 10000

// issueRowCounter returns the current issues-table row count, or an error if
// the table is unreachable (fresh install → table doesn't exist yet). The
// caller uses the error as the "no warning" signal. Variable so tests in this
// package that exercise runMigrations against a non-DB mock can stub out the
// query without panicking on QueryRowContext.
var issueRowCounter = func(ctx context.Context, db DBConn) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM issues").Scan(&n)
	return n, err
}

// emitLargeRigNotice writes the one-line large-rig warning to out when the
// issues count exceeds largeRigThreshold. An error from the counter is
// treated as "fresh install / table missing" and suppresses the warning —
// see be-8ja for the UX rationale.
func emitLargeRigNotice(out io.Writer, count int64, err error) {
	if err != nil || count <= largeRigThreshold {
		return
	}
	fmt.Fprintf(out, "Large rig detected (%d issues). This migration may take up to 90 seconds; do not interrupt.\n", count)
}

// migrationWatchdogInterval is the default interval between soft watchdog
// warnings for a single long-running migration.
const migrationWatchdogInterval = 5 * time.Minute

// migrationWatchdogIntervalEnv overrides migrationWatchdogInterval.
const migrationWatchdogIntervalEnv = "BEADS_MIGRATION_WATCHDOG_INTERVAL"

// migrationWatchdogIntervalDuration returns the configured watchdog interval.
// BEADS_MIGRATION_WATCHDOG_INTERVAL overrides the compiled-in default. Valid
// time.ParseDuration strings ("10m", "90s") and bare numbers treated as
// seconds ("90") are both accepted; unset, empty, unparsable, or non-positive
// values fall back to migrationWatchdogInterval. This is the full contract of
// internal/storage/dolt/store.go's parseTimeout, bare-seconds included —
// mirrored rather than reused because that function is unexported in another
// package.
func migrationWatchdogIntervalDuration() time.Duration {
	raw := strings.TrimSpace(os.Getenv(migrationWatchdogIntervalEnv))
	if raw == "" {
		return migrationWatchdogInterval
	}
	if d, err := time.ParseDuration(raw); err == nil {
		if d > 0 {
			return d
		}
		return migrationWatchdogInterval
	}
	// Bare numbers mean seconds, matching parseTimeout. Without this an
	// operator setting the value to 90 gets 5m and no diagnostic.
	if d, err := time.ParseDuration(raw + "s"); err == nil && d > 0 {
		return d
	}
	return migrationWatchdogInterval
}

// runMigrationWithWatchdog runs fn — the same call runMigrations already
// makes to execMigrationBody — while a background timer watches elapsed
// time. If fn is still running after interval, it logs a WARN line to out
// naming the migration's version, name, and elapsed time, and repeats every
// additional interval for as long as fn keeps running, so an operator
// watching logs can tell "still working" from "stopped emitting anything".
//
// This is observability only, never a circuit breaker: fn receives exactly
// the ctx this function received (no wrapping timeout/cancel), and fn's
// returned error is passed through unchanged. Migrations are allowed to run
// arbitrarily long by design — store.go's own initSchema comment cites
// migration 0047's full-table is_blocked recompute as a real example — and
// no confirmed production hang exists today. See bd show be-m65rs for the
// full rationale before turning this into a hard abort.
func runMigrationWithWatchdog(ctx context.Context, out io.Writer, version int, name string, interval time.Duration, fn func(ctx context.Context) error) error {
	start := time.Now()
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				fmt.Fprintf(out, "WARN: migration %04d (%s) still running after %s — watchdog check every %s, this is not an error\n",
					version, name, time.Since(start).Round(time.Millisecond), interval)
			}
		}
	}()

	// Deferred so the warner is stopped on every exit path, including a panic
	// out of fn — Dolt's embedded engine can panic out of DDL, and a caller
	// that recovers rather than dying (internal/httpapi/server.go's middleware
	// recovers everything except http.ErrAbortHandler and keeps serving) would
	// otherwise orphan the ticker goroutine, which goes on writing "still
	// running" to the un-gated watchdogStderr for a migration that is no longer
	// running. A straight-line close/wait after fn returns leaks in exactly
	// that case.
	defer func() {
		close(done)
		wg.Wait()
	}()

	return fn(ctx)
}

// humanMigrationName turns "0033_add_date_indexes.up.sql" into
// "add_date_indexes" for the progress line.
func humanMigrationName(filename string) string {
	s := strings.TrimSuffix(filename, ".up.sql")
	parts := strings.SplitN(s, "_", 2)
	if len(parts) < 2 {
		return s
	}
	return parts[1]
}

// DBConn is the minimal interface satisfied by *sql.DB, *sql.Tx, and *sql.Conn.
// It provides query and exec methods needed by the migration runner.
type DBConn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SchemaSkewError is returned when the DB schema version is ahead of the
// binary's known version (forward drift). Stale binary queries may fail with
// cryptic SQL errors like "column X could not be found in any table in scope".
type SchemaSkewError struct {
	DBVersion     int
	BinaryVersion int
}

func (e *SchemaSkewError) Error() string {
	delta := e.DBVersion - e.BinaryVersion
	unit := "migrations"
	if delta == 1 {
		unit = "migration"
	}
	return fmt.Sprintf("schema version mismatch: database is at v%d, binary knows up to v%d (%d %s ahead)",
		e.DBVersion, e.BinaryVersion, delta, unit)
}

// UserMessage returns the full multi-line error block for terminal output.
func (e *SchemaSkewError) UserMessage() string {
	return e.Error() + "\n" +
		"\n" +
		"  Your bd binary is stale. Queries for dropped or renamed columns will fail\n" +
		"  with cryptic SQL errors (e.g. \"column X could not be found in any table in scope\").\n" +
		"\n" +
		"  Rebuild from main:\n" +
		"    CGO_ENABLED=0 go build -tags gms_pure_go ./cmd/bd\n" +
		"\n" +
		"  Or install the latest release:\n" +
		"    CGO_ENABLED=0 go install -tags gms_pure_go github.com/steveyegge/beads/cmd/bd@latest\n" +
		"\n" +
		"  To proceed despite the risk (some read commands may still work):\n" +
		"    BD_IGNORE_SCHEMA_SKEW=1 bd <command>\n" +
		"    bd --ignore-schema-skew <command>\n"
}

// EscapeHint returns the escape-hatch string for JSON error output.
func (e *SchemaSkewError) EscapeHint() string {
	return "BD_IGNORE_SCHEMA_SKEW=1 bd <command>  or  bd --ignore-schema-skew <command>"
}

// IsSchemaSkewError reports whether err (or any error it wraps) is a
// *SchemaSkewError.
func IsSchemaSkewError(err error) bool {
	var e *SchemaSkewError
	return errors.As(err, &e)
}

// checkSchemaSkew queries the DB's current schema version and returns a
// *SchemaSkewError if the DB is ahead of the binary. Returns nil for a fresh
// DB (version=0) or when BD_IGNORE_SCHEMA_SKEW=1 (prints a warning instead).
func checkSchemaSkew(ctx context.Context, db DBConn) error {
	// CurrentVersion treats a missing schema_migrations table as version 0, so
	// this is safe to call before migrations have created the table: a
	// brand-new database (version 0) falls through the no-op check below. That
	// matters on the writable open path, where the guard runs before initSchema
	// creates the table on a fresh database.
	currentVersion, err := CurrentVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("schema skew check: %w", err)
	}
	return forwardDriftError(currentVersion)
}

// forwardDriftError is checkSchemaSkew's verdict on a version already read.
func forwardDriftError(currentVersion int) error {
	if currentVersion == 0 || currentVersion <= LatestVersion() {
		return nil
	}
	if os.Getenv("BD_IGNORE_SCHEMA_SKEW") == "1" {
		fmt.Fprintf(os.Stderr,
			"Warning: schema skew ignored — database (v%d) is ahead of binary (v%d); some queries may fail\n",
			currentVersion, LatestVersion())
		return nil
	}
	return &SchemaSkewError{DBVersion: currentVersion, BinaryVersion: LatestVersion()}
}

// CheckForwardDrift reports a *SchemaSkewError when the database's schema
// version is AHEAD of the binary's (forward drift). It accepts any DBConn (a
// pooled *sql.DB or a pinned *sql.Conn), so both the read-only store path
// (where MigrateUp is skipped) and the writable open path (where MigrateUp
// no-ops on a forward-drifted DB rather than erroring) can fail fast before a
// query hits a dropped or renamed column.
func CheckForwardDrift(ctx context.Context, db DBConn) error {
	return checkSchemaSkew(ctx, db)
}

// SchemaBehindError is returned when a database is opened on a path that
// cannot migrate it (read-only opens) and its schema version is behind the
// binary's. Without this check the open succeeds and queries fail later with
// cryptic unknown-column/table errors (bd-578h9.12).
type SchemaBehindError struct {
	DBVersion     int
	BinaryVersion int
	// Gateway marks a database a gateway server serves. The gateway owns its
	// schema and bd never migrates it, so the remedy is the server
	// administrator's rather than `bd migrate schema`, the same line
	// uow.checkTeamServerSchema draws for a beads-team-server schema.
	Gateway bool
	// ProxiedRemote marks a database a proxied-server workspace reads that
	// syncs with a Dolt remote (bd-5hl9dg). There the bare
	// `bd migrate schema` is refused, by the remote-migrate gate on a
	// remote-backed database (#4259) and by the proxied front door
	// (gastownhall/beads#6656), so the remedy names the forced verb and the
	// one-clone rule it confirms. Set by
	// the proxied provider, which knows both facts; the version check does not.
	ProxiedRemote bool
}

func (e *SchemaBehindError) Error() string {
	if e.Gateway {
		return fmt.Sprintf("schema version mismatch: database is at v%d, binary expects v%d; the gateway server owns this database's schema and bd never migrates it — ask the server administrator to upgrade the database, or keep using a bd release that matches schema v%d",
			e.DBVersion, e.BinaryVersion, e.DBVersion)
	}
	if e.ProxiedRemote {
		return fmt.Sprintf("schema version mismatch: database is at v%d, binary expects v%d; bd does not migrate a database without explicit consent — this proxied-server workspace's database syncs with a Dolt remote, so the bare `bd migrate schema` refuses here: run `bd migrate schema --force` on ONE clone of that remote only, keep using a bd release that matches schema v%d, or set BD_IGNORE_SCHEMA_SKEW=1 to open it anyway (queries that need what the pending migrations add still fail)",
			e.DBVersion, e.BinaryVersion, e.DBVersion)
	}
	return fmt.Sprintf("schema version mismatch: database is at v%d, binary expects v%d; bd does not migrate a database without explicit consent — run `bd migrate schema` in that workspace to migrate, keep using a bd release that matches schema v%d, or set BD_IGNORE_SCHEMA_SKEW=1 to open it anyway (queries that need what the pending migrations add still fail)",
		e.DBVersion, e.BinaryVersion, e.DBVersion)
}

// IsSchemaBehindError reports whether err (or any error it wraps) is a
// *SchemaBehindError.
func IsSchemaBehindError(err error) bool {
	var e *SchemaBehindError
	return errors.As(err, &e)
}

// CheckBehindDrift returns a *SchemaBehindError when the database's schema
// version is behind the binary's. Used by read-only opens, which skip
// MigrateUp by design (bd-6dnrw.32) — the paths that previously auto-migrated
// foreign databases (GH#3231) now need a clear open-time failure instead of
// unknown-column errors at query time. BD_IGNORE_SCHEMA_SKEW=1 downgrades it
// to a warning, mirroring forward drift. A fresh DB (version 0) is reported
// as behind too: it has no readable schema at all.
func CheckBehindDrift(ctx context.Context, db *sql.DB) error {
	currentVersion, err := CurrentVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("schema behind-drift check: %w", err)
	}
	return behindDriftError(currentVersion)
}

// behindDriftError is CheckBehindDrift's verdict on a version already read.
func behindDriftError(currentVersion int) error {
	if currentVersion >= LatestVersion() {
		return nil
	}
	if os.Getenv("BD_IGNORE_SCHEMA_SKEW") == "1" {
		fmt.Fprintf(os.Stderr,
			"Warning: schema skew ignored — database (v%d) is behind binary (v%d) and is opened without migrating; some queries may fail\n",
			currentVersion, LatestVersion())
		return nil
	}
	return &SchemaBehindError{DBVersion: currentVersion, BinaryVersion: LatestVersion()}
}

// CheckReadableDrift is the drift check for an open that reads a database at
// its current schema instead of migrating it: a read-only open, or one through
// a gateway server, which owns its schema. From one version read it refuses
// forward drift as CheckForwardDrift does, and a database BEHIND the binary
// only when table lacks one of columns, the columns the caller's reads
// select, with CheckBehindDrift's *SchemaBehindError and escape hatch.
//
// A behind database that has all of them stays open: it keeps serving reads
// at its current schema until its operator consents to the migration
// (bd-578h9.5, gastownhall/beads#5920). One that lacks any of them cannot
// answer a single such read, and without this check it would open fine and
// then fail every read with an unknown-column error. A database at the
// binary's version costs only the version read CheckForwardDrift makes.
func CheckReadableDrift(ctx context.Context, db DBConn, table string, columns []string) error {
	currentVersion, err := CurrentVersion(ctx, db)
	if err != nil {
		return fmt.Errorf("schema drift check: %w", err)
	}
	if currentVersion >= LatestVersion() {
		return forwardDriftError(currentVersion)
	}
	missing, err := missingColumns(ctx, db, table, columns)
	if err != nil {
		return fmt.Errorf("schema drift check: %w", err)
	}
	if len(missing) == 0 {
		return nil
	}
	return behindDriftError(currentVersion)
}

// missingColumns returns the entries of columns that table lacks, all of them
// when the table does not exist. Names compare case-insensitively, as MySQL
// compares column names. It lists the one table with SHOW COLUMNS for
// showColumnExists's reason (Dolt answers INFORMATION_SCHEMA.COLUMNS by
// scanning every database on the server), and only after
// tableInCurrentDatabase has found the table, because a SHOW COLUMNS that
// fails pins the pooled session to its catalog snapshot (be-bv7x). table is
// a hardcoded identifier, never user input.
func missingColumns(ctx context.Context, db DBConn, table string, columns []string) ([]string, error) {
	exists, err := tableInCurrentDatabase(ctx, db, table)
	if err != nil {
		return nil, fmt.Errorf("checking table %s: %w", table, err)
	}
	present := map[string]bool{}
	if exists {
		//nolint:gosec // G201: table is a hardcoded identifier, never user input.
		rows, err := db.QueryContext(ctx, "SHOW COLUMNS FROM "+table)
		if err != nil {
			return nil, fmt.Errorf("listing %s columns: %w", table, err)
		}
		defer func() { _ = rows.Close() }()
		cols, err := rows.Columns()
		if err != nil {
			return nil, fmt.Errorf("listing %s columns: %w", table, err)
		}
		// The first of SHOW COLUMNS' cells (Field, Type, Null, ...) is the name.
		cells := make([]sql.RawBytes, len(cols))
		dest := make([]any, len(cols))
		for i := range cells {
			dest[i] = &cells[i]
		}
		for rows.Next() {
			if err := rows.Scan(dest...); err != nil {
				return nil, fmt.Errorf("listing %s columns: %w", table, err)
			}
			if len(cells) > 0 {
				present[strings.ToLower(string(cells[0]))] = true
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("listing %s columns: %w", table, err)
		}
	}
	var missing []string
	for _, column := range columns {
		if !present[strings.ToLower(column)] {
			missing = append(missing, column)
		}
	}
	return missing, nil
}

type dirtyTableState struct {
	staged bool
}

var doltStatusTableNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

//go:embed migrations/*.up.sql
var upMigrations embed.FS

//go:embed migrations/ignored/*.up.sql
var upIgnoredMigrations embed.FS

type migrationSource struct {
	// files is an fs.FS rather than the embed.FS behind it so a test can
	// append a synthetic later step to the ignored series
	// (SetIgnoredMigrationFilesForTest); production uses the embedded bundles.
	files       fs.FS
	dir         string
	cursorTable string
	// sentinelTables are tables this series is responsible for creating. A
	// non-zero cursor is only believed while they all exist: the cursor is a
	// claim about the schema, and a claim contradicted by the schema is worth
	// less than no claim at all. See cursorRealityFloor.
	//
	// INVARIANT: no future migration in this series may DROP or RENAME a
	// sentinel. Older binaries in the field check their own sentinel list
	// against the live schema, so removing one would make every healthy newer
	// database read as "contradicted" to them and re-run their whole series.
	// TestSentinelTablesAreCreatedByTheSeries enforces the creating side only;
	// the dropping side is this comment.
	sentinelTables []string
	// sentinelFlooredTables are clone-local tables whose absence contradicts an
	// otherwise at-latest cursor, but — unlike sentinelTables — only back to
	// each table's own replayFloor rather than unconditionally to 0. events,
	// bd_events_journal, and bd_events_seq are dolt_ignored (never part of
	// committed history, so a fresh clone can arrive at-latest without them)
	// but floor-0 would replay ignored/0007's unguarded
	// `UPDATE wisps SET is_blocked = 0` (see schemaSentinelColumn.replayFloor)
	// for a table absence that says nothing about migrations that predate it.
	//
	// INVARIANT: no future migration in this series may DROP or RENAME a
	// floored sentinel table. Older binaries in the field check their own
	// sentinel list against the live schema, so removing one would make every
	// healthy newer database read as "contradicted" to them and replay the
	// series from their floor. TestSentinelFlooredTablesAreCreatedByTheSeries
	// enforces the creating side only; the dropping side is this comment.
	sentinelFlooredTables []schemaSentinelTable
	// sentinelColumns are clone-local columns whose absence contradicts an
	// otherwise at-latest cursor. Unlike a missing sentinel table, a missing
	// column disbelieves the cursor only back to the column's replayFloor: it
	// says nothing about the migrations that ran long before the column
	// existed, and replaying those is not free (see schemaSentinelColumn).
	//
	// INVARIANT: no future migration in this series may DROP or RENAME a
	// sentinel column (or the table carrying it). Older binaries in the field
	// check their own sentinel list against the live schema, so removing one
	// would make every healthy newer database read as "contradicted" to them
	// and replay the series from their floor. TestSentinelColumnsAreCreatedByTheSeries
	// enforces the creating side only; the dropping side is this comment.
	sentinelColumns []schemaSentinelColumn
}

type schemaSentinelTable struct {
	table string
	// replayFloor is the highest cursor value this sentinel's absence still
	// leaves believable — same semantics and the same two constraints as
	// schemaSentinelColumn.replayFloor, applied to a whole table's presence
	// instead of one column's.
	replayFloor int
	// lossNotice, when set, is the operator warning migrate prints when the
	// replay is about to re-create this table EMPTY on a clone whose cursor
	// says it was already created (cursor above replayFloor): the table was
	// lost, not never made, and what it held is gone. Empty for a table whose
	// re-creation loses nothing anyone relies on.
	lossNotice string
}

// lostTableNoticeOut is where migrate writes a sentinel table's lossNotice.
// Like watchdogStderr it is deliberately NOT terminal-gated: a lost table is
// a data loss an operator must see on every surface, piped or not.
// Overridable in tests.
var lostTableNoticeOut io.Writer = os.Stderr

type schemaSentinelColumn struct {
	table  string
	column string
	// replayFloor is the highest cursor value this sentinel's absence still
	// leaves believable. When the column is missing, currentVersion returns
	// min(cursor, replayFloor) rather than 0, so only migrations above the
	// floor replay. Two constraints fix it:
	//
	//   (i)  Every migration at or below the floor must stay OUT of the replay.
	//        The column's absence is no evidence at all about migrations that
	//        predate it, and replaying them is destructive: ignored/0007's
	//        unguarded `UPDATE wisps SET is_blocked = 0` re-fires the
	//        ON UPDATE CURRENT_TIMESTAMP on wisps.updated_at, silently
	//        restamping every wisp on a plane with no history to restore from
	//        (#5981 harm class). ignored/0015 is the guarded successor and is
	//        genuinely pending on those stores, so the recompute still happens
	//        — just without the timestamp damage.
	//   (ii) The migration that creates the column AND the migration that
	//        creates the table carrying it must both be ABOVE the floor, so the
	//        replay can still heal both shapes the column probe collapses
	//        (sentinelColumnExists): table absent entirely, and table present
	//        but column-less. A floor above the table's creator would strand
	//        the table-absent shape in a permanent re-migration loop.
	//
	// TestSentinelColumnsAreCreatedByTheSeries pins the floor to those two
	// files, so a future renumbering breaks CI rather than users.
	replayFloor int
}

// wispIDTombstonesLossNotice is wisp_id_tombstones' lossNotice.
const wispIDTombstonesLossNotice = "WARNING: wisp_id_tombstones was missing and is being re-created EMPTY. " +
	"The ids retaining retention sweeps (--retain-ids) retired on the wisps plane of this clone are " +
	"creatable again: a create naming one is no longer refused, so an operation keyed by such an id can run " +
	"twice. Treat this clone as a new logical scope for wisps-plane idempotency keys (reset the producers' keys) " +
	"before relying on them."

var (
	mainSource = migrationSource{
		files:       upMigrations,
		dir:         "migrations",
		cursorTable: "schema_migrations",
	}
	ignoredSource = migrationSource{
		files:       upIgnoredMigrations,
		dir:         "migrations/ignored",
		cursorTable: "ignored_schema_migrations",
		// Created by ignored 0001 (the series' foundation) and required by
		// the wisp write path. wisp_dependencies is the one gh 5033 reports
		// missing; wisps is checked too so a partially materialized database
		// is caught by whichever is absent.
		sentinelTables: []string{"wisps", "wisp_dependencies"},
		// events is created by ignored/0019 (floor 18: everything at or below
		// must stay out of the replay, and 0019 itself must stay in it) and
		// bd_events_journal/bd_events_seq are both created by ignored/0022
		// (floor 21, same reasoning). All three are dolt_ignored and never
		// part of committed history, so a clone can arrive with the cursor
		// at-latest but without them — exactly the leases shape below, except
		// a whole-table absence rather than a column-on-an-existing-table one.
		//
		// The journal tables are ignored unconditionally; events is the one
		// version-gated pattern ({"events", 62} below), so strictly its
		// ignore is only asserted once the main cursor reaches 0062. That is
		// safe here rather than a hole: this replay runs on the ignored plane,
		// which migrateUpAfterReconcile only reaches after the main pass
		// succeeded, and a main pass from below 62 applies
		// 0062_events_dolt_ignore, whose REPLACE INTO dolt_ignore lands
		// before the ignored plane is touched. So the clamp can never have
		// 0019 re-create events as tracked-at-HEAD.
		sentinelFlooredTables: []schemaSentinelTable{
			{table: "events", replayFloor: 18},
			{table: "bd_events_journal", replayFloor: 21},
			{table: "bd_events_seq", replayFloor: 21},
			// wisp_id_tombstones is created by ignored/0030 (floor 29, same
			// reasoning). A clone that lost it would otherwise fail every
			// create closed — the retired-id probe reads it — with no path
			// back short of a hand repair; the replay re-creates it on the
			// next write-intent open. Re-created EMPTY, which is a loss of
			// the wisps-plane tombstones: a new logical scope for anything
			// that relied on them (see migrations/ignored/0030). The wisps
			// rows can survive the loss, so nothing else on the clone shows
			// it; the notice is the only signal, and it is printed on every
			// surface rather than recorded where a consumer could read it.
			{table: "wisp_id_tombstones", replayFloor: 29, lossNotice: wispIDTombstonesLossNotice},
		},
		// A historical ignored-v16 ordinal collision can leave the local
		// leases table present but without the column frozen 0016 adds; a
		// database materialized out of band can be missing the leases table
		// altogether. The column probe reads both shapes as absent and the
		// replay heals both: 0012 re-creates the table, 0016 adds the column.
		//
		// The floor of 11 is what keeps that heal from also being a data loss.
		// Every released tree (v1.1.0, v1.1.2, v1.2.x) tops the ignored series
		// at 0011 and has no leases table, so on the first open by a binary
		// carrying this sentinel the probe fails and — unclamped — the whole
		// 0001–0025 series replays, dragging in ignored/0007 and restamping
		// wisps.updated_at across the plane. Believing the cursor up to 11
		// applies exactly the pending tail 0012–0025 instead.
		sentinelColumns: []schemaSentinelColumn{{table: "leases", column: "granted_node", replayFloor: 11}},
	}
)

var (
	latestOnce        sync.Once
	latestVer         int
	latestIgnoredOnce sync.Once
	latestIgnoredVer  int
)

// doltIgnorePatterns is the canonical set of clone-local table patterns every
// database must carry in dolt_ignore. Four of them are historically seeded as
// one-shot up.sql side effects of migrations 0019/0028, which never re-execute
// once the schema_migrations cursor is at-latest: a database materialized
// out-of-band (table-by-table copy/rename, dump restore) arrives with the
// cursor at-latest and misses them permanently, so wisp/local-state churn
// pollutes dolt_status and feeds the dirty-table migration gates. MigrateUp
// re-asserts the full set idempotently at the top of every write-mode open.
var doltIgnorePatterns = []string{
	// Table-rebuild intermediates: the ignored series stages every rebuild
	// through a __temp__<table> that is renamed to the final (ignored) name.
	// Unlike the journal tables below, a __temp__ name CAN reach the
	// versioned plane — that is the incident this pattern fixes, and
	// ignored_cursor_untrack.go's scratch can still be sitting at HEAD on a
	// lineage whose repair window a blanket commit caught before this
	// shipped. What holds instead is the weaker invariant
	// versionGatedDoltIgnorePatterns actually needs: no __temp__ table is
	// one whose COMMITTED lineage is ever read back, so suppressing its
	// staging can strand no data. Every creator disposes of its own
	// intermediate within the pass that made it — by renaming onto an
	// already-ignored final name (ignored/0001, 0002, 0012, 0022; main
	// 0055, 0064), by dropping it outright (main 0062's __temp__events_flip,
	// the one main-plane intermediate that is never renamed), or, for the
	// untrack scratch, by a sweep that forces past this very pattern
	// (dropIgnoredCursorScratch). A new __temp__ producer owes the same.
	// So the pattern needs no version gate, but it prevents residue rather
	// than repairing it: where an older binary already committed some other
	// __temp__X at HEAD, the pattern keeps that table's drop or rename delta
	// out of every ignore-filtered staging candidate set (dirtyTables with
	// excludeIgnored, existingCommittableTables), so no migration commit
	// stages it, and dolt pull refuses the uncommitted non-add delta until
	// the store is repaired by hand. And it must be asserted before the
	// ignored series runs: under @@dolt_transaction_commit=1 an unignored
	// CREATE __temp__X auto-commits a real table at HEAD, and the rename to
	// the ignored final name then leaves an unstageable "__temp__X -> X"
	// rename half in dolt_status that wedges the store for every open behind
	// the dirty-table guard. This binary's own pass turns that setting off
	// for its session (suspendTransactionCommit, GH#4470), so the pattern
	// now guards the passes of binaries without the suspension, and keeps
	// another auto-commit session on a shared server from sweeping an
	// intermediate into its commit. dolt matches ignore patterns with ? * %
	// only — underscores are literal — so this covers exactly the __temp__
	// prefix.
	"__temp__%",
	// The events journal tables (bd-opisf) are seeded here rather than
	// version-gated: they have never existed on the versioned plane, so
	// asserting the pattern before 0064 runs is what keeps the CREATE from
	// landing as tracked-at-HEAD in the first place.
	"bd_events_journal",
	"bd_events_seq",
	"ignored_schema_migrations",
	"leases",
	"local_metadata",
	"repo_mtimes",
	"wisp_%",
	"wisps",
}

// versionGatedDoltIgnorePatterns are ignore patterns whose table was moved
// onto the ignored plane by a specific main-lane migration, so re-asserting
// them is only correct once the main cursor has reached that version. Seeding
// them unconditionally would strand a pre-flip database whose migration pass
// is refused (remote-migrate gate, dirty-table gate): the table would still
// be tracked-and-versioned while the pattern suppressed all staging of it, so
// its writes would silently stop being committed. The gate matters only for
// the out-of-band heal path — on a normal upgrade the flip migration itself
// registers the pattern in the same pass.
var versionGatedDoltIgnorePatterns = []struct {
	pattern        string
	minMainVersion int
}{
	{"events", 62}, // 0062_events_dolt_ignore (bd-red8u)
}

// doltIgnoreSeedCandidates is the pattern set this open should assert: the
// canonical patterns plus any version-gated pattern the main cursor
// qualifies. The cursor table may not exist yet (first-ever run, before
// mainSource.migrate bootstraps it): treat that as version 0 and skip the
// gated ones — the flip migration registers its own pattern when it applies.
func doltIgnoreSeedCandidates(ctx context.Context, db DBConn) []string {
	candidates := make([]string, 0, len(doltIgnorePatterns)+len(versionGatedDoltIgnorePatterns))
	candidates = append(candidates, doltIgnorePatterns...)
	mainVersion, err := mainSource.currentVersion(ctx, db)
	if err != nil {
		mainVersion = 0
	}
	for _, gated := range versionGatedDoltIgnorePatterns {
		if mainVersion < gated.minMainVersion {
			continue
		}
		candidates = append(candidates, gated.pattern)
	}
	return candidates
}

// missingDoltIgnorePatterns reports which candidates have no row in
// dolt_ignore yet, i.e. exactly the ones an INSERT IGNORE would actually
// insert. The probe is a single `WHERE pattern IN (...)` so the equality that
// decides it is the COLUMN's own collation — the same comparison the primary
// key uses to swallow an INSERT IGNORE — rather than Go string equality
// guessing at it. The returned values are the STORED spellings, which under a
// case-insensitive collation may differ in case from the candidate, so they
// are matched back case-insensitively; the candidate set has no two entries
// that collide under case folding, and under a case-sensitive collation the
// database only ever returns exact matches, so the fold cannot mis-attribute.
//
// A read failure is not fatal: dolt_ignore does not exist on a never-migrated
// database (the first INSERT creates it), and that path is privileged by
// construction. Treat the probe as "nothing present" and let the writes run,
// which is exactly the pre-read behavior. A partial read (the query succeeds
// but iteration fails partway) degrades identically: the half-filled result is
// discarded so it can never misclassify a registered pattern as missing.
func missingDoltIgnorePatterns(ctx context.Context, db DBConn, candidates []string) []string {
	present := make(map[string]bool, len(candidates))
	placeholders := make([]string, len(candidates))
	args := make([]any, len(candidates))
	for i, pattern := range candidates {
		placeholders[i] = "?"
		args[i] = pattern
	}
	query := "SELECT pattern FROM dolt_ignore WHERE pattern IN (" + strings.Join(placeholders, ", ") + ")"
	if rows, err := db.QueryContext(ctx, query, args...); err == nil {
		readErr := false
		for rows.Next() {
			var stored string
			if err := rows.Scan(&stored); err != nil {
				readErr = true
				break
			}
			present[strings.ToLower(stored)] = true
		}
		// rows.Err() surfaces an iteration failure that rows.Next() swallowed;
		// a Scan error above is tracked separately because rows.Err() does not
		// report it. Either way the read did not complete.
		if err := rows.Err(); err != nil {
			readErr = true
		}
		_ = rows.Close()
		// A partial read must not drive the write decision. If iteration failed
		// partway, present is half-filled, so a genuinely-registered pattern
		// would be misclassified as missing and draw a spurious INSERT IGNORE —
		// the exact command-denied write this seed exists to avoid on a
		// SELECT/DML-only fence. Discard the partial map so a partial read
		// degrades to the same "nothing present" blind-write as a query-level
		// failure, which only ever runs on the privileged opener.
		if readErr {
			present = nil
		}
	}
	missing := make([]string, 0, len(candidates))
	for _, pattern := range candidates {
		if present[strings.ToLower(pattern)] {
			continue
		}
		missing = append(missing, pattern)
	}
	return missing
}

// seedDoltIgnorePatterns idempotently asserts the canonical dolt_ignore
// patterns and reports whether it actually changed anything.
//
// It READS before it writes, and issues no statement at all for a pattern
// that is already registered. That is not an optimization: the store is
// opened by every client, including a wire client coming through the hosted
// or box fence, whose operator grant is deliberately SELECT/DML-on-data-only.
// A blind `INSERT IGNORE` is a write for privilege purposes even when it
// changes nothing, so the unconditional form made a correctly-seeded database
// un-openable through a fence, and the only way to open it was to grant
// INSERT on dolt_ignore — which lets a wire client register a pattern for
// `issues` and silently stop its own writes from ever being committed. The
// read costs one round trip and removes the need for that grant.
//
// The write path is unchanged where a write is genuinely owed: INSERT IGNORE
// leaves existing rows untouched, so an explicit operator override (pattern
// present with ignored=false) is respected even in the race where the probe
// missed it. On an under-seeded database the new rows land in the working set
// and take effect immediately; who commits them depends on the pass: when
// migration work is needed, MigrateUp exempts dolt_ignore from the
// pre-existing-dirty guards as pass-owned state (same treatment as the
// aux-rekey tables) and stageSchemaTables commits it with the pass; on the
// no-work short-circuit, MigrateUp commits the seed itself in a scoped,
// labeled commit (keyed off the changed return value) so the heal converges
// in one pass instead of riding along inside an unrelated later commit.
func seedDoltIgnorePatterns(ctx context.Context, db DBConn) (bool, error) {
	changed := false
	for _, pattern := range missingDoltIgnorePatterns(ctx, db, doltIgnoreSeedCandidates(ctx, db)) {
		res, err := db.ExecContext(ctx, "INSERT IGNORE INTO dolt_ignore VALUES (?, true)", pattern)
		if err != nil {
			return changed, fmt.Errorf("seeding dolt_ignore pattern %q: %w", pattern, err)
		}
		// A RowsAffected error degrades to changed=false for that row: the
		// seed then stays an uncommitted working-set diff swept up by the
		// next commit, exactly the pre-scoped-commit behavior.
		if n, raErr := res.RowsAffected(); raErr == nil && n > 0 {
			changed = true
		}
	}
	return changed, nil
}

// commitSeededDoltIgnore stages and commits freshly seeded dolt_ignore rows
// in a scoped, labeled commit. Both MigrateUp paths use it: on the no-work
// short-circuit nothing downstream would ever commit the seed, and on the
// migration path the seed must be committed before the first step so an
// interrupted pass leaves a clean working set (#4566 self-heal contract).
//
// --skip-empty because on a @@dolt_transaction_commit=1 server the seed's
// INSERTs were already dolt-committed at their own transaction boundaries,
// so there is nothing left to stage: without it the labeled commit dies with
// "nothing to commit" and takes the whole pass down on exactly the stores an
// under-seeded heal targets. The seed is durable either way; only the commit
// label is lost on that path.
func commitSeededDoltIgnore(ctx context.Context, db DBConn) error {
	if err := DrainCall(ctx, db, "CALL DOLT_ADD('dolt_ignore')"); err != nil {
		return fmt.Errorf("staging seeded dolt_ignore patterns: %w", err)
	}
	if err := DrainCall(ctx, db, "CALL DOLT_COMMIT('-m', 'schema: seed dolt_ignore patterns', '--skip-empty')"); err != nil {
		return fmt.Errorf("committing seeded dolt_ignore patterns: %w", err)
	}
	return nil
}

func LatestVersion() int {
	latestOnce.Do(func() {
		latestVer = mainSource.latest()
	})
	return latestVer
}

func LatestIgnoredVersion() int {
	latestIgnoredOnce.Do(func() {
		latestIgnoredVer = ignoredSource.latest()
	})
	return latestIgnoredVer
}

func CurrentVersion(ctx context.Context, db DBConn) (int, error) {
	return mainSource.currentVersion(ctx, db)
}

func CurrentIgnoredVersion(ctx context.Context, db DBConn) (int, error) {
	return ignoredSource.currentVersion(ctx, db)
}

func PendingVersions(ctx context.Context, db DBConn) ([]int, error) {
	return mainSource.pendingVersions(ctx, db)
}

func PendingIgnoredVersions(ctx context.Context, db DBConn) ([]int, error) {
	return ignoredSource.pendingVersions(ctx, db)
}

func AllMigrationsSQL() string {
	var b strings.Builder
	b.WriteString(mainSource.bootstrapSQL())
	b.WriteString(";\n")
	for _, f := range mainSource.list() {
		data, err := fs.ReadFile(mainSource.files, mainSource.dir+"/"+f.name)
		if err != nil {
			continue
		}
		b.WriteString(cliCompatibleMigrationSQL(f.name, string(data)))
		sum := sha256.Sum256(data)
		fmt.Fprintf(&b, "\nINSERT IGNORE INTO %s (version, content_hash) VALUES (%d, '%s');\n",
			mainSource.cursorTable, f.version, hex.EncodeToString(sum[:]))
	}
	return b.String()
}

// MigrationSQL returns the frozen SQL content of a main-source migration
// file by name (e.g. "0057_events_value_columns_idempotent_longtext.up.sql"),
// read from the same embedded FS runMigrations applies in production
// (see mainSource.files above). It exists for tests outside this package
// (internal/storage/embeddeddolt's engine-based frozen-guard tests) that need
// to execute the byte-exact frozen migration content through a real engine:
// reading the file from disk by a package-relative path does not reliably
// resolve across every CI execution context, while the embedded FS is always
// available and is, in fact, higher-fidelity -- it is the literal bytes
// runMigrations itself applies, not a copy that could drift from the build.
// Read-only; callers cannot use it to mutate or bypass the frozen-file
// hygiene guard (scripts/check-migration-hygiene.sh).
func MigrationSQL(name string) (string, error) {
	data, err := fs.ReadFile(mainSource.files, mainSource.dir+"/"+name)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// IgnoredMigrationSQL is MigrationSQL's ignored-lane counterpart: the frozen
// bytes of an ignored-source migration file (e.g. "0019_create_events.up.sql"),
// for engine-based frozen-guard tests of clone-local DDL.
func IgnoredMigrationSQL(name string) (string, error) {
	data, err := fs.ReadFile(ignoredSource.files, ignoredSource.dir+"/"+name)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// PlannedMigrationSQL returns the SQL the runner executes for a main-source
// migration file: its frozen bytes, or those bytes with the file's registered
// execution plan applied (migration_body_plans.go). For tests outside this
// package that compare the executed body with the frozen one.
func PlannedMigrationSQL(name string) (string, error) {
	return mainSource.plannedMigrationSQL(name)
}

// PlannedIgnoredMigrationSQL is PlannedMigrationSQL's ignored-lane
// counterpart.
func PlannedIgnoredMigrationSQL(name string) (string, error) {
	return ignoredSource.plannedMigrationSQL(name)
}

func (m migrationSource) plannedMigrationSQL(name string) (string, error) {
	data, err := fs.ReadFile(m.files, m.dir+"/"+name)
	if err != nil {
		return "", err
	}
	version, err := parseVersion(name)
	if err != nil {
		return "", fmt.Errorf("parsing version of %s: %w", name, err)
	}
	return m.plannedMigrationBody(version, name, data)
}

func parseVersion(name string) (int, error) {
	parts := strings.SplitN(name, "_", 2)
	if len(parts) == 0 {
		return 0, fmt.Errorf("no version prefix")
	}
	return strconv.Atoi(parts[0])
}

// MigrateUpTo applies main-source migrations up to and including maxVersion,
// without the dirty-table guards, backfills, rekeys, or ignored-source pass
// that MigrateUp layers on. It exists so cross-upgrade-boundary tests
// (bd-6dnrw.16) can reconstruct the schema as it stood at a historical
// release and use it as a Dolt merge ancestor. Production code must use
// MigrateUp: stopping short of the latest version on a real database leaves
// it half-upgraded by design.
func MigrateUpTo(ctx context.Context, db DBConn, maxVersion int) (int, error) {
	applied, _, err := mainSource.migrate(ctx, db, maxVersion)
	return applied, err
}

// MigrateIgnoredUpTo is MigrateUpTo for the dolt-ignored source: it applies
// ignored-source migrations up to and including maxVersion and nothing else.
// Test support only, for reconstructing a historical clone-local schema;
// production code must use MigrateUp.
func MigrateIgnoredUpTo(ctx context.Context, db DBConn, maxVersion int) (int, error) {
	applied, _, err := ignoredSource.migrate(ctx, db, maxVersion)
	return applied, err
}

// MigrateUp brings both migration sources (main and dolt-ignored) to the
// binary's latest versions, with all open-time reconciles, guards, backfills
// and rekeys. db must be a single session held for the whole call — pin a
// connection (database/sql *sql.Conn) the way the production callers do: the
// pass suspends and restores @@SESSION.dolt_transaction_commit on it
// (suspendTransactionCommit), and a pooled *sql.DB would let the SET land on
// one connection while the migrations run on another.
func MigrateUp(ctx context.Context, db DBConn) (int, error) {
	// Consent gate first, before ANY write — dolt_ignore seeding included: an
	// existing database with pending main-sequence migrations must stay
	// byte-identical when the operator has not consented (see
	// migrate_consent.go). Fresh and already-current databases pass through.
	if err := checkMigrateConsent(ctx, db); err != nil {
		return 0, err
	}
	return migrateUpConsented(ctx, db)
}

// migrateUpConsented is MigrateUp past its consent gate. It exists for the one
// caller whose consent the gate's version test cannot see: an open holding
// fresh-bootstrap heal authority, which proves it created the database it is
// migrating (see MigrateUpWithLock). Every other caller goes through MigrateUp.
func migrateUpConsented(ctx context.Context, db DBConn) (int, error) {
	// Re-assert the canonical dolt_ignore patterns before anything else, and
	// in particular before the migrationWorkNeeded short-circuit: a database
	// whose migration cursors arrived at-latest without executing the seeding
	// migrations (out-of-band table copy) reports no work needed and
	// would otherwise never be healed.
	seedChanged, err := seedDoltIgnorePatterns(ctx, db)
	if err != nil {
		return 0, err
	}

	// Asserting the pattern is not enough on a lineage old enough to have
	// COMMITTED the ignored-lane cursor table: dolt_ignore only exempts
	// tables that were never tracked, so the pattern above is inert there and
	// the table stays permanently dirty, wedging every pull
	// (gastownhall/beads#4356). Untracking it is a one-time repair, but it
	// belongs here rather than in a numbered migration for the same reason
	// the seed does — the affected databases are at-latest, so the
	// short-circuit below would skip it — plus one the seed does not have: a
	// pull from a not-yet-healed peer can re-introduce the tracked table,
	// which only a probe that runs at EVERY open can catch.
	healed, err := healTrackedIgnoredCursorTable(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("untracking legacy %s: %w", ignoredSource.cursorTable, err)
	}

	// A heal counts toward the returned total because every caller of this
	// function asks the same question of it — did this pass change the
	// database? — and a heal answers yes emphatically: it runs DDL and moves
	// HEAD. Reporting 0 told DoltStore.Open not to rebuild the pool it had
	// already pinned to the pre-migration session root (be-itm5: that
	// connection serves stale reads and does not self-heal on retry), and
	// told `bd migrate` to print "already at vN" and skip commandDidWrite
	// immediately after minting a fleet-visible commit. The heal's own log
	// line, not this counter, is what tells an operator WHAT happened.
	reconciled := 0
	if healed {
		reconciled = 1
	}

	applied, err := migrateUpAfterReconcile(ctx, db, seedChanged)
	return applied + reconciled, err
}

// migrateUpAfterReconcile is MigrateUp's migration pass proper, split out so
// the open-time reconciles above it have exactly one place to contribute to
// the reported total.
func migrateUpAfterReconcile(ctx context.Context, db DBConn, seedChanged bool) (applied int, err error) {
	needed, err := migrationWorkNeeded(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("checking schema migration work: %w", err)
	}
	if !needed {
		// No migration pass will run, so nothing downstream commits the seed:
		// it would sit as an uncommitted working-set diff until an unrelated
		// write/pull sweeps it into its commit (and a read-only repo carries
		// it indefinitely). Commit it here, scoped and labeled, so the
		// out-of-band-copy heal converges in one pass.
		if seedChanged {
			if err := commitSeededDoltIgnore(ctx, db); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}

	// Past the converged early return so a no-work open issues no extra
	// statements; ahead of every write the pass makes. Restored on every
	// return below; a failed restore is joined to, never replaces, the
	// pass's own result.
	restoreTransactionCommit, err := suspendTransactionCommit(ctx, db)
	if err != nil {
		return 0, err
	}
	defer func() { err = joinRestoreError(err, restoreTransactionCommit()) }()

	dirtyBeforeAll, err := dirtyTables(ctx, db, false)
	if err != nil {
		return 0, fmt.Errorf("reading pre-migration status: %w", err)
	}
	// dolt_ignore is pass-owned state: seedDoltIgnorePatterns above may have
	// just dirtied it on an under-seeded database. Exempting it from the
	// pre-existing-dirty guards (like the aux-rekey tables below) keeps the
	// pending-migration and changed-signature gates off it.
	delete(dirtyBeforeAll, "dolt_ignore")
	if err := unstagePreExistingTables(ctx, db, dirtyBeforeAll); err != nil {
		return 0, fmt.Errorf("unstaging pre-migration tables: %w", err)
	}
	// The seed must not ride the migration pass: every step of the pass
	// commits atomically, and a pass killed between steps must leave a CLEAN
	// working set (the #4566 self-heal contract) — but the seeded dolt_ignore
	// rows would stay dirty until the pass's final commit, so an interrupted
	// retry sees a dirty working set and refuses to converge. Commit the seed
	// scoped and labeled now, after pre-existing staged tables were unstaged
	// (so nothing else rides into the commit) and before the first step runs.
	if seedChanged {
		if err := commitSeededDoltIgnore(ctx, db); err != nil {
			return 0, err
		}
	}
	dirtyBefore, err := committableDirtyTables(ctx, db)
	if err != nil {
		return 0, fmt.Errorf("reading pre-migration status: %w", err)
	}
	delete(dirtyBefore, "dolt_ignore")
	// A pass killed between a step's cursor row and its commitMigrationStep
	// left that one step in the working set, and the guard below would refuse
	// its debris on every later open. When the working set is provably nothing
	// but that step (findStrandedStep names the conditions), finish it with
	// the commit it missed and go on; any other dirty set reaches the guard
	// unchanged. Counted in the total because it moves HEAD, for the reason
	// the cursor heal above is, so every return below reports it.
	//
	// It runs ahead of the aux-rekey exemption below on purpose. On a lineage
	// that still owes the aux rekey (below main 51 or 61) that exemption drops
	// events, comments and the snapshot tables from dirtyBefore, but a step
	// that alters one of them (0049 alters comments) dirties it as its own
	// work, and an uninterrupted pass commits it with the step. Hidden from
	// findStrandedStep, it would ride the pass's final commit instead, and a
	// second kill after a later step's commit would leave HEAD claiming the
	// step without that change. Seen here, an aux table is still recognized
	// only when the step's SQL touches it.
	_, cursorDirty := dirtyBeforeAll[mainSource.cursorTable]
	stranded, err := mainSource.findStrandedStep(ctx, db, cursorDirty, dirtyBefore)
	if err != nil {
		return 0, fmt.Errorf("checking for a stranded migration step: %w", err)
	}
	finished := 0
	if stranded != nil {
		if err := mainSource.finishStrandedStep(ctx, db, stranded); err != nil {
			return 0, err
		}
		for _, table := range stranded.tables {
			delete(dirtyBefore, table)
		}
		finished = 1
	}
	// Captured before the main migrations run: the aux re-key uses it to
	// distinguish the lineage's first rekey-aware migration (run the pass) from
	// a fresh clone of an already-converged lineage (record the marker only,
	// bd-578h9.4). Read up front because the dirtyBefore exemption just below is
	// derived from it (auxRekeyExemptTables).
	mainVersionBefore, err := mainSource.currentVersion(ctx, db)
	if err != nil {
		return finished, fmt.Errorf("reading pre-migration schema version: %w", err)
	}
	// A previous pass that crashed mid-aux-rekey left its partial UPDATEs
	// dirty in the working set with the in-progress sentinel still recorded
	// (bd-578h9.16). Those tables are this pass's own migration state, not
	// pre-existing user writes: dropping them from dirtyBefore exempts them
	// from the changed-signature guard (the resumed rekey is about to change
	// them) and lets stageSchemaTables commit them with the rest of the pass.
	//
	// A table skipped for #11131 encoding drift (#4380) needs the same
	// exemption on the pass that retries it, and needs it more: the
	// changed-signature guard below reads dirty tables through dolt_diff, which
	// decodes exactly the cells that panic — so leaving a drifted table in
	// dirtyBefore would fail the pass on the read, re-creating the unopenable
	// database this exemption path exists to rescue.
	//
	// auxRekeyExemptTables returns exactly the tables the upcoming
	// rekeyAuxRowIDsAllPasses will rewrite, computed from the same per-pass
	// selection the rewrite uses. Scoping the exemption to that set — rather
	// than blanket-exempting all four aux tables whenever any rewrite is in
	// flight — keeps a post-marker resume, which touches only the recorded
	// drifted subset, from dropping a non-drifted aux table's pre-existing user
	// edits out of dirtyBefore and into the migration commit (#4380).
	auxRekeyExempt, err := auxRekeyExemptTables(ctx, db, mainVersionBefore)
	if err != nil {
		return finished, err
	}
	for name := range auxRekeyExempt {
		delete(dirtyBefore, name)
	}
	touchedDirtyTables, err := mainSource.pendingMigrationDirtyTables(ctx, db, dirtyBefore)
	if err != nil {
		return finished, fmt.Errorf("checking dirty tables against pending migrations: %w", err)
	}
	// The ignored series is checked here too, before any numbered migration
	// or rekey runs, so its refusal applies none of them (the seed and
	// cursor-heal preparations above may already have run) and can be the
	// same *DirtyTablesError the working-set-reconcile opens tolerate
	// (gastownhall/beads#5816). The ignored cursor is read before the main
	// series runs; no main migration advances it, but a sentinel table that
	// goes missing mid-pass can leave more ignored migrations pending, so a
	// plain-error backstop re-checks just before ignoredSource.migrate
	// (gastownhall/beads#5168). It reads the same committable set: rows in
	// dolt-ignored tables (wisps, wisp_comments, ...) are clone-local
	// working-set data that stageSchemaTables never stages and
	// unstageIgnoredTables keeps out of the migration commit, so the
	// ignored migrations may alter them in place. Committable tables the
	// ignored series touches (0002 deletes child_counters rows) still refuse.
	touchedIgnoredDirtyTables, err := ignoredSource.pendingMigrationDirtyTables(ctx, db, dirtyBefore)
	// A failed ignored read must not mask a main-series refusal: that typed
	// error is what the reconcile opens recover from, and the open after the
	// recovery reads the ignored series again. So the read error returns only
	// when the main series has nothing to refuse.
	if err != nil && len(touchedDirtyTables) == 0 {
		return finished, fmt.Errorf("checking dirty tables against pending ignored migrations: %w", err)
	}
	if len(touchedDirtyTables) > 0 || len(touchedIgnoredDirtyTables) > 0 {
		tables := append(touchedDirtyTables, touchedIgnoredDirtyTables...)
		sort.Strings(tables)
		guardErr := &DirtyTablesError{Tables: slices.Compact(tables)}
		// gastownhall/beads#8818: the refused tables may be nothing but an
		// unrecorded step's own leftovers — empty new tables the next
		// pending main migration creates, beside a clean main cursor. A
		// step that died on a denied statement (an account without ALTER)
		// left exactly that, and the 'bd dolt commit' this error prescribes
		// would checkpoint half a schema while the cursor still reads the
		// pre-step version. That one provable shape is discarded and the
		// step re-run from the top; every other dirty set reaches the
		// guard exactly as before.
		discarded := false
		if len(touchedDirtyTables) > 0 && len(touchedIgnoredDirtyTables) == 0 && err == nil {
			var discardErr error
			discarded, discardErr = mainSource.discardUnrecordedStepTables(ctx, db, cursorDirty, touchedDirtyTables, mainVersionBefore)
			if discardErr != nil {
				return finished, errors.Join(guardErr, discardErr)
			}
		}
		if !discarded {
			return finished, guardErr
		}
		for _, table := range touchedDirtyTables {
			delete(dirtyBefore, table)
		}
	}
	// gastownhall/beads#7037: the is_blocked repair commits issues,
	// dependencies and metadata, so none may carry user changes into it.
	if err := refuseDirtyIsBlockedRepairInputs(ctx, db, mainVersionBefore, dirtyBefore); err != nil {
		return finished, err
	}
	dirtyBeforeSignatures, err := dirtyTableSignatures(ctx, db, dirtyBefore)
	if err != nil {
		return finished, fmt.Errorf("reading pre-migration dirty table diffs: %w", err)
	}

	applied, mainColumnAdded, err := mainSource.migrate(ctx, db, 0)
	applied += finished
	if err != nil {
		return applied, err
	}

	backfilled, err := ensureBackfilledCustomStatusesCustomTypes(ctx, db)
	if err != nil {
		return applied, fmt.Errorf("backfill custom tables: %w", err)
	}

	// #4259: rewrite any per-clone-random dependency ids (minted by 0043's
	// DEFAULT (UUID()) before this fix) to the deterministic key, so independently
	// migrated clones converge to byte-identical, merge-safe dependencies. Runs
	// here, after the schema migrations (0050 has asserted the canonical schema),
	// and only on a pass where migration work was needed.
	//
	// #5268: ignored migration 0026 is what makes "migration work was needed"
	// true one more time on every existing clone, so the now merge-aware re-key
	// reaches the databases a pre-1.3.0 binary left half-re-keyed at the latest
	// main version. It is also why this call sits ABOVE ignoredSource.migrate:
	// the marker records only if the re-key returned, so an aborted re-key is
	// retried on the next open instead of the database claiming it migrated.
	//
	// dirtyBefore goes in because that same ordering means the changed-signature
	// guard below runs AFTER the marker is durably recorded: a re-key that wrote
	// into a pre-existing dirty table would fail the pass once and then never
	// retry. The re-key refuses at plan time instead, before any write.
	rekeyed, err := rekeyDependencyIDs(ctx, db, dirtyBefore)
	if err != nil {
		// The two refusals the re-key raises deliberately carry their own
		// user-facing recovery text and are matched with errors.As by the
		// callers that must stay open (embeddeddolt's non-strict intents), so
		// they travel unwrapped rather than under a mechanical prefix.
		var dirtyErr *DirtyTablesError
		var conflictErr *DependencyRekeyConflictError
		if errors.As(err, &dirtyErr) || errors.As(err, &conflictErr) {
			return applied, err
		}
		return applied, fmt.Errorf("rekey dependency ids: %w", err)
	}
	backfilled = backfilled || rekeyed

	// bd-6dnrw.2: converge the events/comments/snapshots primary keys that
	// migration 0037 randomized per-clone, the same hazard class on the aux
	// tables. Gated on the clone-local ignored marker (recorded later in this
	// pass by ignoredSource.migrate) so it runs exactly once per clone instead
	// of churning synced rows on every later migration pass — and on the
	// pre-pass main cursor, so fresh clones of converged lineages record the
	// marker without re-running the rewrite (bd-578h9.4).
	// ...and the bd-ri8bd sibling: one more pass over the same tables for the
	// rows minted with random UUIDv7 ids between the initial backfill and the
	// switch to content-derived ids at insert time. Same machinery, own
	// marker/sentinel/shipped-version gates, one shared cursor read.
	auxRekeyed, err := rekeyAuxRowIDsAllPasses(ctx, db, mainVersionBefore)
	if err != nil {
		return applied, fmt.Errorf("rekey aux row ids: %w", err)
	}
	backfilled = backfilled || auxRekeyed

	// gastownhall/beads#7037: an owed repair committed at HEAD re-arms ignored
	// 0032 even when this clone's cursor already records it.
	repairOwed, err := rearmOwedIsBlockedRepair(ctx, db)
	if err != nil {
		return applied, err
	}

	// Backstop for the ignored-series check before the migrations: that read
	// came before the main series ran, and the ignored cursor is clamped by
	// sentinel tables, so anything that removes one mid-pass (a main step, a
	// rekey, a concurrent writer) can leave ignored migrations newly pending
	// that touch a dirty committable table. Refuse before they apply. This is
	// deliberately a plain error, not *DirtyTablesError: main steps have
	// already committed, and the working-set-reconcile opens that tolerate
	// that type must not let a commit checkpoint a half-applied pass. The
	// next open re-reads the ignored cursor before migrating and so returns
	// the typed, recoverable refusal (gastownhall/beads#5168).
	lateIgnoredDirtyTables, err := ignoredSource.pendingMigrationDirtyTables(ctx, db, dirtyBefore)
	if err != nil {
		return applied, fmt.Errorf("checking dirty tables against pending ignored migrations: %w", err)
	}
	if len(lateIgnoredDirtyTables) > 0 {
		return applied, fmt.Errorf("ignored schema migrations that became pending during the migration pass alter pre-existing dirty tables: %s (the main migrations already applied; re-run the open to refuse before any migration runs)", strings.Join(lateIgnoredDirtyTables, ", "))
	}

	appliedIgnored, ignoredColumnAdded, err := ignoredSource.migrate(ctx, db, 0)
	// The owed repair commits inside the ignored pass, so every return from
	// here on reports it, a failed one included.
	applied += committedIsBlockedRepair(ctx, db, repairOwed)
	if err != nil {
		return applied, fmt.Errorf("ignored migrations: %w", err)
	}
	if err := unstageIgnoredTables(ctx, db); err != nil {
		return applied, fmt.Errorf("unstaging ignored migration tables: %w", err)
	}

	if applied == 0 && !backfilled && appliedIgnored == 0 && !mainColumnAdded && !ignoredColumnAdded {
		return applied, nil
	}
	changedDirtyTables, err := changedDirtyTableSignatures(ctx, db, dirtyBeforeSignatures)
	if err != nil {
		return applied, fmt.Errorf("checking pre-existing dirty table diffs: %w", err)
	}
	if len(changedDirtyTables) > 0 {
		return applied, fmt.Errorf("pre-existing dirty tables changed during schema migration: %s", strings.Join(changedDirtyTables, ", "))
	}

	staged, err := stageSchemaTables(ctx, db, dirtyBefore)
	if err != nil {
		return applied, fmt.Errorf("staging migrations: %w", err)
	}
	if !staged {
		return applied, nil
	}
	if err := DrainCall(ctx, db, "CALL DOLT_COMMIT('-m', 'schema: apply migrations')"); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "nothing to commit") {
			return applied, fmt.Errorf("committing migrations: %w", err)
		}
	}

	return applied, nil
}

// migrationWorkNeeded deliberately does NOT consult the aux-rekey drift record
// (auxRowRekeyDriftedKey): the #4380 retry is opportunistic, not eager. A
// database that is otherwise fully current re-enters the rekey path only on the
// next pass that has other migration work to do, so a table left divergent by
// repaired-but-not-yet-reconverged drift converges then rather than on the very
// next open. This keeps steady-state opens free of a local_metadata probe; the
// skip log already tells the user convergence is deferred to a later migration
// pass (see rekeyAuxRowIDsPending). Making a repaired DB re-converge immediately
// would mean folding that drift record in here — a deliberate non-goal for now.
func migrationWorkNeeded(ctx context.Context, db DBConn) (bool, error) {
	if !mainSource.atLatest(ctx, db) || !ignoredSource.atLatest(ctx, db) {
		return true, nil
	}
	// A database already at the latest numbered migration still needs work if it
	// predates the content_hash column (gastownhall/beads#4259 reporter fix No.2).
	// Without this, MigrateUp short-circuits before migrate() runs the idempotent
	// ALTER, so the recording/detection surface is never installed on exactly the
	// already-upgraded databases the fix is meant to protect.
	hasMainHash, err := mainSource.hasContentHashColumn(ctx, db)
	if err != nil {
		return false, err
	}
	if !hasMainHash {
		return true, nil
	}
	hasIgnoredHash, err := ignoredSource.hasContentHashColumn(ctx, db)
	if err != nil {
		return false, err
	}
	if !hasIgnoredHash {
		return true, nil
	}
	backfillNeeded, err := needsBackfilledCustomStatusesCustomTypes(ctx, db)
	if err != nil || backfillNeeded {
		return backfillNeeded, err
	}
	// gastownhall/beads#7037: an owed is_blocked repair committed at HEAD
	// (pulled from a peer, or left on this branch by an interrupted pass)
	// still needs the ignored 0032 pass at current cursors.
	return isBlockedRepairOwedAtHead(ctx, db)
}

func committableDirtyTables(ctx context.Context, db DBConn) (map[string]dirtyTableState, error) {
	tables, err := dirtyTables(ctx, db, true)
	if err != nil {
		return nil, err
	}
	delete(tables, mainSource.cursorTable)
	delete(tables, ignoredSource.cursorTable)
	return tables, nil
}

func stagedDirtyTables(tables map[string]dirtyTableState) []string {
	var staged []string
	for table, state := range tables {
		if state.staged {
			staged = append(staged, table)
		}
	}
	sort.Strings(staged)
	return staged
}

func unstagePreExistingTables(ctx context.Context, db DBConn, tables map[string]dirtyTableState) error {
	staged := stagedDirtyTables(tables)
	if len(staged) > 0 {
		log.Printf("schema migration unstaging pre-existing staged tables: %s", strings.Join(staged, ", "))
	}
	for _, table := range staged {
		if err := DrainCall(ctx, db, "CALL DOLT_RESET(?)", table); err != nil {
			return fmt.Errorf("dolt reset %s: %w", table, err)
		}
	}
	return nil
}

func unstageIgnoredTables(ctx context.Context, db DBConn) error {
	tables, err := existingIgnoredTables(ctx, db)
	if err != nil {
		return err
	}
	return unstagePreExistingTables(ctx, db, tables)
}

func dirtyTableSignatures(ctx context.Context, db DBConn, tables map[string]dirtyTableState) (map[string]string, error) {
	signatures := make(map[string]string, len(tables))
	names := sortedDirtyTableNames(tables)
	for _, table := range names {
		signature, err := dirtyTableSignature(ctx, db, table)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", table, err)
		}
		signatures[table] = signature
	}
	return signatures, nil
}

func changedDirtyTableSignatures(ctx context.Context, db DBConn, before map[string]string) ([]string, error) {
	var changed []string
	names := sortedSignatureTableNames(before)
	for _, table := range names {
		signature, err := dirtyTableSignature(ctx, db, table)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", table, err)
		}
		if signature != before[table] {
			changed = append(changed, table)
		}
	}
	return changed, nil
}

func sortedDirtyTableNames(tables map[string]dirtyTableState) []string {
	names := make([]string, 0, len(tables))
	for table := range tables {
		names = append(names, table)
	}
	sort.Strings(names)
	return names
}

func sortedSignatureTableNames(signatures map[string]string) []string {
	names := make([]string, 0, len(signatures))
	for table := range signatures {
		names = append(names, table)
	}
	sort.Strings(names)
	return names
}

func dirtyTableSignature(ctx context.Context, db DBConn, table string) (string, error) {
	if !doltStatusTableNameRE.MatchString(table) {
		return "", fmt.Errorf("unsafe dolt status table name %q", table)
	}
	//nolint:gosec // table comes from dolt_status; dolt_diff requires a literal table argument.
	rows, err := db.QueryContext(ctx, "SELECT * FROM dolt_diff('HEAD', 'WORKING', "+sqlStringLiteral(table)+")")
	if err != nil {
		return "", err
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return "", err
	}

	var rowSignatures []string
	for rows.Next() {
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return "", err
		}

		var b strings.Builder
		for i, column := range columns {
			if isDiffMetadataColumn(column) {
				continue
			}
			b.WriteString(column)
			b.WriteByte('=')
			writeSignatureValue(&b, values[i])
			b.WriteByte(0)
		}
		rowSignatures = append(rowSignatures, b.String())
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	sort.Strings(rowSignatures)

	h := sha256.New()
	for _, row := range rowSignatures {
		_, _ = h.Write([]byte(row))
		_, _ = h.Write([]byte{0xff})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isDiffMetadataColumn(column string) bool {
	switch strings.ToLower(column) {
	case "from_commit", "to_commit", "from_commit_date", "to_commit_date":
		return true
	default:
		return false
	}
}

func sqlStringLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `''`)
	return "'" + s + "'"
}

func writeSignatureValue(b *strings.Builder, v any) {
	switch typed := v.(type) {
	case nil:
		b.WriteString("<nil>")
	case []byte:
		b.Write(typed)
	default:
		b.WriteString(fmt.Sprintf("%v", typed))
	}
}

func stageSchemaTables(ctx context.Context, db DBConn, dirtyBefore map[string]dirtyTableState) (bool, error) {
	dirtyAfter, err := dirtyTables(ctx, db, true)
	if err != nil {
		return false, err
	}

	tableSet := make(map[string]struct{})
	for table := range dirtyAfter {
		if _, wasDirty := dirtyBefore[table]; wasDirty {
			continue
		}
		tableSet[table] = struct{}{}
	}
	tablesAfter, err := existingCommittableTables(ctx, db)
	if err != nil {
		return false, err
	}
	for table := range tablesAfter {
		if _, wasDirty := dirtyBefore[table]; wasDirty {
			continue
		}
		tableSet[table] = struct{}{}
	}

	tables := make([]string, 0, len(tableSet))
	for table := range tableSet {
		tables = append(tables, table)
	}
	sort.Strings(tables)

	for _, table := range tables {
		if err := DrainCall(ctx, db, "CALL DOLT_ADD('-f', ?)", table); err != nil {
			return false, fmt.Errorf("dolt add %s: %w", table, err)
		}
	}
	return len(tables) > 0, nil
}

func existingCommittableTables(ctx context.Context, db DBConn) (map[string]struct{}, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT t.TABLE_NAME
		FROM INFORMATION_SCHEMA.TABLES t
		WHERE t.TABLE_SCHEMA = DATABASE()
		  AND t.TABLE_TYPE = 'BASE TABLE'
		  AND NOT EXISTS (
			SELECT 1 FROM dolt_ignore di
			WHERE di.ignored = 1
			  AND t.TABLE_NAME LIKE di.pattern
		  )
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := make(map[string]struct{})
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			return nil, err
		}
		tables[table] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

func existingIgnoredTables(ctx context.Context, db DBConn) (map[string]dirtyTableState, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT s.table_name, s.staged
		FROM dolt_status s
		WHERE EXISTS (
			SELECT 1 FROM dolt_ignore di
			WHERE di.ignored = 1
			  AND s.table_name LIKE di.pattern
		)
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := make(map[string]dirtyTableState)
	for rows.Next() {
		var table string
		var staged bool
		if err := rows.Scan(&table, &staged); err != nil {
			return nil, err
		}
		tables[table] = dirtyTableState{staged: staged}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

func dirtyTables(ctx context.Context, db DBConn, excludeIgnored bool) (map[string]dirtyTableState, error) {
	query := `
		SELECT s.table_name, s.staged
		FROM dolt_status s
	`
	if excludeIgnored {
		query += `
		WHERE NOT EXISTS (
			SELECT 1 FROM dolt_ignore di
			WHERE di.ignored = 1
			AND s.table_name LIKE di.pattern
		)
		`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tables := make(map[string]dirtyTableState)
	for rows.Next() {
		var table string
		var staged bool
		if err := rows.Scan(&table, &staged); err != nil {
			return nil, err
		}
		state := tables[table]
		state.staged = state.staged || staged
		tables[table] = state
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return tables, nil
}

type migrationFile struct {
	version int
	name    string
}

// cursorTableColumns are the columns bootstrapSQL creates, in order. The
// #4356 untrack reconcile copies cursor rows out to a scratch table and back
// by NAME, so a column added to bootstrapSQL without being added here would be
// silently dropped from every database that reconcile repairs.
// TestCursorTableColumnsMatchBootstrapSQL is what keeps the two together.
var cursorTableColumns = []string{"version", "applied_at", "content_hash"}

func (m migrationSource) bootstrapSQL() string {
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
	version INT PRIMARY KEY,
	applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	content_hash CHAR(64)
)`, m.cursorTable)
}

// hasContentHashColumn reports whether the cursor table already carries the
// content_hash column. A not-yet-created table simply reports false.
func (m migrationSource) hasContentHashColumn(ctx context.Context, db DBConn) (bool, error) {
	return showColumnExists(ctx, db, m.cursorTable, "content_hash")
}

// showColumnExists reports whether table carries column, probing the ONE table
// with SHOW COLUMNS rather than INFORMATION_SCHEMA.COLUMNS, whose predicate Dolt
// does not push down: on a server hosting ~30 databases the INFORMATION_SCHEMA
// form scanned every database and took 5-6 s per probe (measured 2026-09-17,
// portharbour, dolt 2.3.x), and cursorRealityFloor runs it on EVERY store open —
// a 15-store federated `gc ready` spent ~80 s of its 90 s here. SHOW COLUMNS on
// the same server answers in 0.15 s.
//
// The LIKE narrows the result set, but the Field name is still compared exactly
// because '_' is a LIKE single-character wildcard (the LIKE literal is left
// unescaped on purpose: the exact compare is the guard, and the repair-path
// mocks pin this literal form). A missing table reports false, as the
// INFORMATION_SCHEMA count did. table and column are the hardcoded
// identifiers the migration series names — never user input.
func showColumnExists(ctx context.Context, db DBConn, table, column string) (bool, error) {
	//nolint:gosec // G201: table and the LIKE literal are migration-series constants.
	rows, err := db.QueryContext(ctx, "SHOW COLUMNS FROM "+table+" LIKE '"+column+"'")
	if err != nil {
		// SHOW COLUMNS errors on a missing table; the INFORMATION_SCHEMA probe
		// returned count 0 instead. Preserve that: an absent table has no columns.
		if dberrors.IsTableNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("checking %s.%s: %w", table, column, err)
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return false, fmt.Errorf("checking %s.%s: %w", table, column, err)
	}
	// SHOW COLUMNS returns Field, Type, Null, Key, Default, Extra (and possibly
	// more on some servers); scan every column into RawBytes and read the first
	// ("Field"), which is the column name.
	cells := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(cols))
	for i := range cells {
		dest[i] = &cells[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return false, fmt.Errorf("checking %s.%s: %w", table, column, err)
		}
		if len(cells) > 0 && string(cells[0]) == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("checking %s.%s: %w", table, column, err)
	}
	return false, nil
}

// ensureContentHashColumn adds the content_hash column to an existing cursor
// table that predates it (gastownhall/beads#4259 reporter fix No.2: record a
// per-migration content hash so two clones at the same MAX(version) but with
// divergent migration content are detectable). Fresh tables already have it via
// bootstrapSQL; this idempotently upgrades older databases without a numbered
// migration. Already-applied rows keep a NULL hash — their migration content is
// not re-read. It reports whether it actually added the column, so MigrateUp can
// treat that ALTER as committable schema work even when no numbered migration or
// backfill ran.
func (m migrationSource) ensureContentHashColumn(ctx context.Context, db DBConn) (bool, error) {
	has, err := m.hasContentHashColumn(ctx, db)
	if err != nil {
		return false, err
	}
	if has {
		return false, nil
	}
	//nolint:gosec // G201: m.cursorTable is a hardcoded constant.
	if _, err := db.ExecContext(ctx, "ALTER TABLE "+m.cursorTable+" ADD COLUMN content_hash CHAR(64)"); err != nil {
		return false, fmt.Errorf("adding %s.content_hash: %w", m.cursorTable, err)
	}
	return true, nil
}

func checkNoDuplicateVersions(files []migrationFile) {
	seen := make(map[int]string, len(files))
	for _, m := range files {
		if prior, ok := seen[m.version]; ok {
			panic(fmt.Sprintf(
				"schema: duplicate migration version %d: %q and %q — renumber one before commit",
				m.version, prior, m.name,
			))
		}
		seen[m.version] = m.name
	}
}

func (m migrationSource) list() []migrationFile {
	entries, err := fs.ReadDir(m.files, m.dir)
	if err != nil {
		panic(fmt.Sprintf("schema: failed to read embedded %s: %v", m.dir, err))
	}
	var files []migrationFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".up.sql") {
			continue
		}
		v, err := parseVersion(e.Name())
		if err != nil {
			panic(fmt.Sprintf("schema: invalid migration filename %q: %v", e.Name(), err))
		}
		files = append(files, migrationFile{version: v, name: e.Name()})
	}
	checkNoDuplicateVersions(files)
	sort.Slice(files, func(i, j int) bool { return files[i].version < files[j].version })
	return files
}

func (m migrationSource) latest() int {
	files := m.list()
	if len(files) == 0 {
		return 0
	}
	return files[len(files)-1].version
}

func (m migrationSource) atLatest(ctx context.Context, db DBConn) bool {
	current, err := m.currentVersion(ctx, db)
	if err != nil {
		return false
	}
	return current >= m.latest()
}

func (m migrationSource) currentVersion(ctx context.Context, db DBConn) (int, error) {
	current, _, err := m.readCursor(ctx, db)
	return current, err
}

// readCursor is currentVersion that also reports the sentinel tables with a
// lossNotice that the cursor claims were created (cursor above their
// replayFloor) and that are absent: the tables the replay that follows will
// re-create empty after a loss.
func (m migrationSource) readCursor(ctx context.Context, db DBConn) (int, []schemaSentinelTable, error) {
	// Probe existence with a query that always SUCCEEDS before ever issuing one
	// that can fail. A Dolt session that issues a failing statement stays
	// pinned to its pre-statement catalog snapshot, so a bare SELECT against a
	// not-yet-created cursor table poisons the pooled connection: tables
	// created afterwards on other connections stay invisible to this one for
	// the rest of its life in the pool (be-bv7x).
	cursorExists, err := tableInCurrentDatabase(ctx, db, m.cursorTable)
	if err != nil {
		return 0, nil, fmt.Errorf("probing %s existence: %w", m.cursorTable, err)
	}
	if !cursorExists {
		return 0, nil, nil
	}

	var current int
	err = db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM "+m.cursorTable).Scan(&current)
	if err != nil && err != sql.ErrNoRows {
		if dberrors.IsTableNotExist(err) {
			return 0, nil, nil
		}
		return 0, nil, fmt.Errorf("reading %s version: %w", m.cursorTable, err)
	}
	if current == 0 {
		return 0, nil, nil
	}
	// A missing cursor TABLE already meant "nothing applied". A cursor whose
	// tables are absent means the same thing and was previously believed
	// (gh 5033, gh 4356): ignored_schema_migrations is itself dolt-ignored and
	// clone-local, so a database materialized out of band — table-by-table
	// copy, dump restore, or a clone that picked up the cursor rows without
	// the clone-local tables they describe — arrives claiming at-latest with
	// no wisps tables. atLatest() then short-circuits migrationWorkNeeded()
	// and the series never re-runs, surfacing much later and much further away
	// as "table not found: wisp_dependencies" on `bd close`.
	//
	// A contradicted cursor is disbelieved only back to the floor of whatever
	// sentinel is missing, not all the way to zero: the absence of a sentinel
	// is evidence about the migration that creates it and everything after,
	// and nothing at all about what ran before. Zeroing anyway replays the
	// whole series, which is not a no-op (see schemaSentinelColumn.replayFloor).
	floor, limited, missing, ferr := m.cursorReality(ctx, db)
	if ferr != nil {
		return 0, nil, ferr
	}
	var lost []schemaSentinelTable
	for _, st := range missing {
		if st.lossNotice != "" && current > st.replayFloor {
			lost = append(lost, st)
		}
	}
	if limited && floor < current {
		current = floor
	}
	return current, lost, nil
}

// cursorRealityFloor reports how much of this series' cursor the live schema
// corroborates. limited is false when nothing is missing (believe the cursor as
// read); otherwise floor is the highest version still believable — 0 for a
// missing sentinel table, and the sentinel's replayFloor for a missing sentinel
// floored table or sentinel column.
//
// Clamping rather than erroring is deliberate: the series is written to be
// re-runnable against a database that already has some of it.
// migrations/ignored/0001 builds each table as __temp__<name> and then
// `RENAME TABLE __temp__x TO x` only when x does not already exist, DROPping
// the temp otherwise; later migrations gate their ALTERs on
// INFORMATION_SCHEMA lookups. So re-running that range repairs the missing
// objects and leaves existing data untouched — which is why this can heal
// rather than merely diagnose.
//
// Sentinel tables are probed first and short-circuit the whole check: they
// floor at 0, so no floored-table or column probe could lower the answer, and
// skipping it keeps this cheap on the path every store open takes. Floored
// tables are then probed together with columns, each clamping floor to the
// lowest replayFloor of anything found absent.
func (m migrationSource) cursorRealityFloor(ctx context.Context, db DBConn) (int, bool, error) {
	floor, limited, _, err := m.cursorReality(ctx, db)
	return floor, limited, err
}

// cursorReality is cursorRealityFloor that also returns the sentinel floored
// tables it found absent. A missing sentinel table short-circuits before the
// floored tables are probed, so on that path none are reported: the whole
// series replays, re-creating them along with everything else.
func (m migrationSource) cursorReality(ctx context.Context, db DBConn) (int, bool, []schemaSentinelTable, error) {
	for _, table := range m.sentinelTables {
		present, err := sentinelTableExists(ctx, db, table)
		if err != nil {
			return 0, false, nil, fmt.Errorf("checking %s sentinel table %s: %w", m.cursorTable, table, err)
		}
		if !present {
			return 0, true, nil, nil
		}
	}
	floor, limited := 0, false
	var missing []schemaSentinelTable
	for _, st := range m.sentinelFlooredTables {
		present, err := sentinelTableExists(ctx, db, st.table)
		if err != nil {
			return 0, false, nil, fmt.Errorf("checking %s sentinel floored table %s: %w", m.cursorTable, st.table, err)
		}
		if present {
			continue
		}
		missing = append(missing, st)
		if !limited || st.replayFloor < floor {
			floor = st.replayFloor
		}
		limited = true
	}
	for _, column := range m.sentinelColumns {
		present, err := sentinelColumnExists(ctx, db, column.table, column.column)
		if err != nil {
			return 0, false, nil, fmt.Errorf("checking %s sentinel column %s.%s: %w", m.cursorTable, column.table, column.column, err)
		}
		if present {
			continue
		}
		if !limited || column.replayFloor < floor {
			floor = column.replayFloor
		}
		limited = true
	}
	return floor, limited, missing, nil
}

// sentinelTableExists is a function variable for the same reason
// issueRowCounter is: it lets the cursor-reality tests exercise the real
// decision without a live database. It runs on EVERY store open
// (cursorRealityFloor: the sentinel and floored-sentinel tables, and the
// column sentinel's carrier), so it takes the SHOW TABLES prober for the
// reason sentinelColumnExists takes SHOW COLUMNS.
var sentinelTableExists = showTableExists

// showTableExists reports whether the session's current database holds table,
// probing with SHOW TABLES rather than INFORMATION_SCHEMA.TABLES. Dolt does not
// push the TABLES predicate down any more than the COLUMNS one: the probe walks
// the catalog of every database on the server. On a sql-server hosting 28
// databases the INFORMATION_SCHEMA read costs 25-30 ms against 0.6 ms for the
// listing (dolt 2.1.8), and the open path asks a dozen times per bd write.
//
// It reads the unfiltered listing and compares names case-insensitively, which
// is what the INFORMATION_SCHEMA count it replaced answers: Dolt resolves and
// counts table names case-insensitively, but its SHOW TABLES LIKE filter
// matches case-sensitively, so a filtered probe would read a table stored as
// BD_EVENTS_SEQ as absent. The comparison is otherwise exact; without a LIKE
// pattern, '_' wildcards cannot match a lookalike either.
//
// Unlike the INFORMATION_SCHEMA count, SHOW TABLES errors when no database is
// selected or the selected one was dropped, so it is only for callers already
// on the target database: the cursor-existence probe in currentVersion, which
// must succeed on any session (be-bv7x), gates it with tableInCurrentDatabase.
// table is a migration-series constant, never user input.
func showTableExists(ctx context.Context, db DBConn, table string) (bool, error) {
	rows, err := db.QueryContext(ctx, "SHOW TABLES")
	if err != nil {
		return false, fmt.Errorf("checking table %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return false, fmt.Errorf("checking table %s: %w", table, err)
	}
	// SHOW TABLES returns Tables_in_<db> (plus Table_type on SHOW FULL TABLES
	// and on some servers); the first column is the table name.
	cells := make([]sql.RawBytes, len(cols))
	dest := make([]any, len(cols))
	for i := range cells {
		dest[i] = &cells[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return false, fmt.Errorf("checking table %s: %w", table, err)
		}
		if len(cells) > 0 && strings.EqualFold(string(cells[0]), table) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("checking table %s: %w", table, err)
	}
	return false, nil
}

// tableInCurrentDatabase is showTableExists for a session that may have no
// usable database: the cursor-existence probe runs on any session, so it must
// never issue a statement that can fail (be-bv7x). SHOW TABLES fails with no
// database selected (1105) and on a session whose database was dropped under
// it (1049); the schemata read answers 0 in both cases instead, which reads
// the table as absent, exactly as the INFORMATION_SCHEMA.TABLES count with
// TABLE_SCHEMA = DATABASE() did. Both reads are one round trip each.
//
// The guard is check-then-act, not atomic: a DROP DATABASE landing between the
// two reads still fails the SHOW TABLES and pins the session. On a *sql.DB the
// two reads may also land on different pooled connections, so the guard holds
// only when every connection in the pool is on the same database (a DSN that
// names it).
func tableInCurrentDatabase(ctx context.Context, db DBConn, table string) (bool, error) {
	var usable int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()",
	).Scan(&usable); err != nil {
		return false, err
	}
	if usable == 0 {
		return false, nil
	}
	return showTableExists(ctx, db, table)
}

// sentinelColumnExists runs on EVERY store open (cursorRealityFloor), so it
// takes the SHOW COLUMNS prober rather than schemaColumnExists's
// INFORMATION_SCHEMA form: 0.15 s against 5-6 s per probe on a Dolt server
// hosting ~30 databases (measured 2026-09-17). The repair paths keep
// schemaColumnExists as is — they run once per migration, not per open.
//
// SHOW COLUMNS fails on a missing table, and the carrier table is exactly what
// a release-lineage store lacks (no leases before ignored/0012). A failing
// statement is not free here: on the store's multiStatements DSN it pins the
// pooled Dolt session to its pre-statement catalog, so a table another
// connection creates afterwards stays "not found" on it (be-bv7x; reproduced
// on dolt 2.1.8 and 2.2.0). So the carrier's existence is read first through
// sentinelTableExists, whose read succeeds whether or not the table is there,
// and SHOW COLUMNS is only sent to a table that is. A missing table reads as a
// missing column, as the INFORMATION_SCHEMA count did.
var sentinelColumnExists = func(ctx context.Context, db DBConn, table, column string) (bool, error) {
	present, err := sentinelTableExists(ctx, db, table)
	if err != nil {
		return false, fmt.Errorf("probing %s: %w", table, err)
	}
	if !present {
		return false, nil
	}
	return showColumnExists(ctx, db, table, column)
}

func (m migrationSource) pendingVersions(ctx context.Context, db DBConn) ([]int, error) {
	current, err := m.currentVersion(ctx, db)
	if err != nil {
		return nil, err
	}
	files := m.list()
	pending := make([]int, 0, len(files))
	for _, mf := range files {
		if mf.version > current {
			pending = append(pending, mf.version)
		}
	}
	return pending, nil
}

func (m migrationSource) pendingMigrationDirtyTables(ctx context.Context, db DBConn, dirtyBefore map[string]dirtyTableState) ([]string, error) {
	if len(dirtyBefore) == 0 {
		return nil, nil
	}
	current, err := m.currentVersion(ctx, db)
	if err != nil {
		return nil, err
	}

	dirtyNames := sortedDirtyTableNames(dirtyBefore)
	touched := make(map[string]struct{})
	for _, mf := range m.list() {
		if mf.version <= current {
			continue
		}
		data, err := fs.ReadFile(m.files, m.dir+"/"+mf.name)
		if err != nil {
			return nil, fmt.Errorf("reading migration %s: %w", mf.name, err)
		}
		sqlText := string(data)
		for _, table := range dirtyNames {
			if migrationSQLTouchesTable(sqlText, table) {
				touched[table] = struct{}{}
			}
		}
	}

	names := make([]string, 0, len(touched))
	for table := range touched {
		names = append(names, table)
	}
	sort.Strings(names)
	return names, nil
}

func migrationSQLTouchesTable(sqlText, table string) bool {
	tableRef := "`?" + regexp.QuoteMeta(table) + "`?"
	// This intentionally scans raw migration text so PREPARE strings that run
	// DDL/DML are treated as real table touches.
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:alter\s+table|update|delete\s+from|insert(?:\s+ignore)?\s+into|replace\s+into|truncate\s+table|drop\s+table|create\s+table(?:\s+if\s+not\s+exists)?|rename\s+table)\s+` + tableRef + `\b`),
		regexp.MustCompile(`(?i)\brename\s+table\b[^;]*\bto\s+` + tableRef + `\b`),
		regexp.MustCompile(`(?i)\bcreate\s+(?:unique\s+)?index\b[^;]*\bon\s+` + tableRef + `\b`),
		regexp.MustCompile(`(?i)\b(?:create\s+(?:or\s+replace\s+)?view|alter\s+view)\s+` + tableRef + `\b`),
	}
	for _, pattern := range patterns {
		if pattern.MatchString(sqlText) {
			return true
		}
	}
	return false
}

// migrationSQLCreatesTable reports whether sqlText creates table with a
// CREATE TABLE [IF NOT EXISTS] statement, PREPARE strings included the way
// migrationSQLTouchesTable counts them. Unlike touches it does not count
// writes into an existing table: a table this returns true for is one the
// migration itself brings into being, the property the unrecorded-step
// discard (#8818) keys on.
func migrationSQLCreatesTable(sqlText, table string) bool {
	tableRef := "`?" + regexp.QuoteMeta(table) + "`?"
	return regexp.MustCompile(`(?i)\bcreate\s+table(?:\s+if\s+not\s+exists)?\s+` + tableRef + `\b`).
		MatchString(sqlText)
}

// DrainCall runs a statement (or multi-statement body) that invokes a Dolt
// stored procedure and fully consumes EVERY result set it returns, leaving the
// pinned connection clean for the next command. Since #8818 every migration
// body statement takes this path too (see execMigrationBody): a multi-
// statement batch that fails mid-file strands result sets in a way no drain
// can recover, which is why bodies are split before they run.
//
// Why this matters is an ERROR-PATH asymmetry in go-sql-driver/mysql, not a
// happy-path gap: mysqlConn.exec (behind ExecContext) does end with
// handleOk.discardResults(), so a CALL that succeeds is drained already. But
// every failure before that line — readResultSetHeaderPacket, skipColumns,
// skipRows — returns early, leaving whatever the server still has queued
// unread on the wire. mysqlRows.Close() has no such exit: it skips unread rows
// and discards remaining result sets unconditionally, which is why routing
// through QueryContext + a deferred Close is drain-safe on both paths.
//
// That asymmetry is reachable here precisely because these call sites tolerate
// an error and keep using the same pinned connection: a multi-statement body
// like 0040 (four INSERT/CALL DOLT_COMMIT pairs) can fail on statement 4 with
// more results queued behind it, and MigrateUp and commitMigrationStep both
// swallow "nothing to commit" and carry on. The next command on that conn —
// the version-record INSERT, a later DOLT_ADD, or RELEASE_LOCK — then dies on
// the still-busy connection ("busy buffer" -> "driver: bad connection"). The
// same shape recurs, at far higher call volume, on every transaction-pinned
// *sql.Tx / *sql.Conn in internal/storage/dolt that runs a tolerate-and-continue
// CALL DOLT_ADD/DOLT_COMMIT/DOLT_MERGE/DOLT_BRANCH pair — unlike a pooled
// *sql.DB connection, a pinned connection can't be discarded by the pool on
// the next checkout, and database/sql does not reset a driver conn before
// handing it back to a future borrower, so an undrained buffer poisons
// whoever acquires that connection next.
//
// This is the necessary half of the fix, not the sufficient half: a
// load-induced transient (or a "nothing to commit" from a no-op commit) can
// still surface mid-migration, and the init retry loop then re-runs the whole
// migration. The frozen non-idempotent migrations (0040 bare-INSERTs its
// dolt_nonlocal_tables rows, 0041 DELETEs then commits them) are made
// replay-safe by pre-migration repairs keyed to their version, not by editing
// their shipped SQL — see preMigrationRepair and migration_repairs.go.
// Most Dolt procedures are called for their side effects alone, and DrainCall
// discards what they return. That is a statement about these CALL SITES, not
// about stored procedures in general: DOLT_PULL and DOLT_MERGE report what they
// did — whether anything merged, and whether it conflicted — only in the row
// they return. A caller that needs that report uses CallReturningRow, which
// drains identically.
func DrainCall(ctx context.Context, db DBConn, query string, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	return drainResultSets(rows, nil)
}

// CallRow is the first row of a CALL's first result set, keyed by column name.
// Dolt's procedure rows mix integers with a nullable message, and their column
// ORDER is a documented-but-unversioned detail (dolt_pull.go pins the
// fast_forward index in a const with a comment warning it must be updated if
// the schema changes), so values are read by name and scanned as NullString.
type CallRow map[string]sql.NullString

// Str returns the named column's text. ok is false when the column is absent
// from the row or is SQL NULL — DOLT_PULL returns a NULL message whenever its
// internal message is empty, which is a distinct outcome from any message it
// might actually spell out.
func (r CallRow) Str(name string) (value string, ok bool) {
	v, present := r[name]
	if !present || !v.Valid {
		return "", false
	}
	return v.String, true
}

// Int returns the named column parsed as an integer. ok is false when the
// column is absent, NULL, or not a number.
func (r CallRow) Int(name string) (value int, ok bool) {
	s, present := r.Str(name)
	if !present {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0, false
	}
	return n, true
}

// CallReturningRow runs a CALL exactly as DrainCall does — consuming every row
// of every result set, so the pinned connection is left clean for the next
// command — and additionally returns the FIRST row of the FIRST result set.
//
// The drain is the load-bearing part and is shared with DrainCall verbatim; see
// DrainCall's comment for the go-sql-driver error-path asymmetry that makes it
// necessary. Scanning a row does not shorten the drain: the loop keeps running
// to the end of every result set whether or not the scan succeeded. Reaching
// for QueryRowContext instead would drain only the first result set and
// reintroduce the busy-buffer bug on the pinned *sql.Tx that the pull path uses.
//
// A CALL that returns no rows at all yields a nil CallRow and a nil error;
// reading a column from a nil CallRow reports absent rather than panicking.
func CallReturningRow(ctx context.Context, db DBConn, query string, args ...any) (CallRow, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var first CallRow
	if err := drainResultSets(rows, &first); err != nil {
		return nil, err
	}
	return first, nil
}

// drainResultSets consumes every row of every result set the statement
// produced. When capture is non-nil the first row of the first result set is
// also scanned into it; every other row is read and discarded, which is what
// frees the connection buffer for the next command.
//
// A scan failure is recorded and the drain continues, so a row this package
// cannot decode still leaves a usable connection behind. The drain's own error
// wins over the scan's: a broken result set explains a failed scan, not the
// other way round.
func drainResultSets(rows *sql.Rows, capture *CallRow) error {
	var scanErr error
	firstSet := true
	for {
		for rows.Next() {
			if capture != nil && firstSet && *capture == nil && scanErr == nil {
				row, err := scanRowByColumn(rows)
				if err != nil {
					scanErr = err
					continue
				}
				*capture = row
			}
		}
		firstSet = false
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return scanErr
}

// scanRowByColumn reads the row the cursor is on into a column-name-keyed map.
func scanRowByColumn(rows *sql.Rows) (CallRow, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]sql.NullString, len(cols))
	targets := make([]any, len(cols))
	for i := range values {
		targets[i] = &values[i]
	}
	if err := rows.Scan(targets...); err != nil {
		return nil, err
	}
	row := make(CallRow, len(cols))
	for i, name := range cols {
		row[name] = values[i]
	}
	return row, nil
}

// execMigrationBody applies one migration file's SQL on the pinned migration
// connection, one statement at a time, each through DrainCall so its result
// sets are consumed. Statement-at-a-time is load-bearing on the error path,
// not the happy path (#8818): Dolt's server executes a multi-statement batch
// past a statement that errors, and go-sql-driver cannot drain the results it
// then streams behind the error, so a failed batch leaves the pinned
// connection unusable ("busy buffer") — precisely the connection the
// failed-step revert (#8818) must keep using to read dolt_status and check
// the step's tables out. A failing single statement is its own last unread
// response; the connection stays clean (see splitMigrationBody).
//
// sqlText is always a compile-time embedded migration body (go:embed above;
// frozen once merged per scripts/check-migration-hygiene.sh), or that body
// with a compile-time, hash-gated execution plan applied
// (migration_body_plans.go) — never runtime or user input. Executing it
// unaltered apart from those plans is the migration contract, so SAST
// "SQL injection" findings on this call are accepted by design.
func execMigrationBody(ctx context.Context, db DBConn, sqlText string) error {
	for _, stmt := range splitMigrationBody(sqlText) {
		if err := DrainCall(ctx, db, stmt); err != nil {
			return err
		}
	}
	return nil
}

// migrate brings the source up to its latest version and returns the number of
// numbered migrations applied plus whether it added the content_hash column to a
// pre-existing cursor table. The column signal lets MigrateUp stage and commit
// that ALTER as schema work even when no numbered migration was applied.
// migrate applies pending migrations from this source. upTo bounds the highest
// version applied; pass 0 for the latest (the production path — only the
// MigrateUpTo test-support path passes a real bound).
func (m migrationSource) migrate(ctx context.Context, db DBConn, upTo int) (int, bool, error) {
	if _, err := db.ExecContext(ctx, m.bootstrapSQL()); err != nil {
		return 0, false, fmt.Errorf("creating %s: %w", m.cursorTable, err)
	}
	columnAdded, err := m.ensureContentHashColumn(ctx, db)
	if err != nil {
		return 0, false, err
	}

	target := m.latest()
	if upTo > 0 && upTo < target {
		target = upTo
	}

	// The cursor is read through currentVersion, never raw: that is where the
	// cursor-reality check lives (gh 5033). A raw read here would believe the
	// contradicted cursor that migrationWorkNeeded just disbelieved — MigrateUp
	// would decide "work needed" on every open, run the whole pass, and then
	// apply nothing, leaving the missing tables missing and the pass to repeat
	// forever. The heal only happens if the applier disbelieves the cursor too.
	current, lost, err := m.readCursor(ctx, db)
	if err != nil {
		return 0, columnAdded, err
	}

	if current >= target {
		return 0, columnAdded, nil
	}
	// The replay below re-creates every lost table empty; say so first.
	for _, st := range lost {
		if upTo == 0 || upTo > st.replayFloor {
			fmt.Fprintln(lostTableNoticeOut, st.lossNotice)
		}
	}

	// commitEachStep gates the per-migration commit to the production path
	// (upTo==0) on the main source. MigrateUpTo's test-support path (upTo>0)
	// and the dolt-ignored source (its cursor and tables are never committed to
	// shared history) both keep the single terminal commit MigrateUp runs.
	commitEachStep := upTo == 0 && m.cursorTable == mainSource.cursorTable
	count, err := runMigrations(ctx, db, m, current, target, commitEachStep)
	return count, columnAdded, err
}

// runMigrations applies migration files from src where minVersion < version <= upTo.
// Pass upTo=0 to apply through the latest version. It is package-private so
// tests can call it directly without needing a live cursor table.
//
// When commitEachStep is set, each numbered migration is committed atomically
// as it applies (see commitMigrationStep): its ALTERs and cursor row land in a
// Dolt commit before the next migration runs, so a crash/kill/timeout anywhere
// in MigrateUp's later backfill/rekey/ignored tail cannot strand this pass's
// applied migrations uncommitted for a retry to trip over (#4566). A kill
// inside a single step still leaves that step's work in the working set. When
// the kill came after the step's cursor row, the next MigrateUp that runs a
// pass recognizes the working set as that step alone (findStrandedStep) and
// finishes it with the commit it missed (finishStrandedStep) before the
// dirty-table guard runs. Recognition is by table, so an uncommitted write
// that landed in one of the step's tables after the kill is committed with
// the step. No pass runs for a stranded step that is the series' latest when
// nothing else is pending: its cursor row already reads latest, so
// migrationWorkNeeded (and alreadyConverged) report no work, and the step
// stays uncommitted until a later commit carries it. A kill before the cursor
// row leaves a body of unknown completeness, and a stranded step beside a
// dirty table it does not touch cannot be told apart from user writes; neither
// is finished, and both reach the guard as before. The guard refuses when a
// pending migration touches a dirty table. When none does (a stranded 0073
// beside an uncommitted config row), it lets the pass run, and the next
// step's commit carries the stranded cursor row without the step's change, as
// it did before this recovery existed.
//
// An error returned while a numbered step is selected, from its snapshots,
// pre-repair, body, updated_at restore, cursor row or step commit, that carries
// a schema-encoding-drift signature comes back as a *SchemaEncodingDriftError
// naming that step (gastownhall/beads#5699). A drift stop keeps its partial
// changes: nothing is skipped, retried or rolled back, and a raw panic is not
// caught. Any other error from before the step's cursor row is attempted comes
// back with the tables the step newly dirtied reverted from the working set
// (revertFailedStep, gastownhall/beads#8818); errors from the cursor row, the
// per-step commit and later statements stay with findStrandedStep and the
// guard, unchanged.
func runMigrations(ctx context.Context, db DBConn, src migrationSource, minVersion, upTo int, commitEachStep bool) (count int, err error) {
	// selected is the numbered step in progress, nil outside one, so a drift
	// error is never attributed to a step it did not come from.
	var selected *migrationFile
	defer func() {
		if selected != nil {
			err = classifyMigrationDrift(err, src, *selected)
		}
	}()

	if upTo == 0 {
		upTo = src.latest()
	}

	// One-shot large-rig notice, ahead of the migration loop below — gated to
	// the main-source pass only. MigrateUp calls runMigrations once for
	// mainSource and once for ignoredSource in the same pass; without this
	// gate a large rig with pending migrations in both sources would print
	// the warning twice (and issue the COUNT(*) query twice) despite the
	// "one-shot" framing. Treats a missing issues table as "fresh install"
	// and emits nothing — on a first-ever run there is no rig to warn about,
	// and the COUNT(*) query would error on the missing table.
	// issueRowCounter/emitLargeRigNotice predate this call site (be-8ja);
	// this just threads them onto main's existing TTY-gated `stderr` writer
	// instead of a second progressOut.
	if src.cursorTable == mainSource.cursorTable {
		rowCount, rowCountErr := issueRowCounter(ctx, db)
		emitLargeRigNotice(stderr, rowCount, rowCountErr)
	}

	for _, mf := range src.list() {
		if mf.version <= minVersion || mf.version > upTo {
			continue
		}
		selected = &mf
		data, err := fs.ReadFile(src.files, src.dir+"/"+mf.name)
		if err != nil {
			return count, fmt.Errorf("reading migration %s: %w", mf.name, err)
		}
		// Resolve the executed body before anything of this step runs, so a
		// plan that no longer matches its frozen file fails the step before
		// its repair, body or cursor row (#6520). The cursor below still
		// hashes data, the frozen bytes.
		body, err := src.plannedMigrationBody(mf.version, mf.name, data)
		if err != nil {
			return count, fmt.Errorf("planning migration %s: %w", mf.name, err)
		}

		// Snapshot the working set BEFORE the pre-migration repair runs, not
		// just before the migration's own SQL. preMigrationRepair (below) can
		// itself mutate synced tables (e.g. #4690's ensureDependenciesIDColumn
		// ALTERs `dependencies`); snapshotting after it ran would misclassify
		// that mutation as pre-existing dirt to exclude from this step's
		// commit, so the repair would sit uncommitted in the working set while
		// the cursor row for this version was already committed -- a killed
		// process between this step and the pass's final commit would leave
		// history claiming the version applied while the repaired table's
		// change was never durably recorded, and the version-gated repair
		// hook cannot re-run to fix it (its version is no longer pending).
		// Snapshotting first makes repair-hook mutations count as this step's
		// own newly-dirtied work, so they land in the same atomic commit as
		// the migration and its cursor row.
		var dirtyBeforeStep map[string]dirtyTableState
		if commitEachStep {
			dirtyBeforeStep, err = dirtyTables(ctx, db, true)
			if err != nil {
				return count, fmt.Errorf("snapshotting dirty tables before %s: %w", mf.name, err)
			}
		}

		// A step that fails before its cursor INSERT is attempted has left
		// whatever statements already ran in the working set (#8818): the
		// next pass would meet them at the #4566 guard, which calls them
		// pre-existing dirt. failStep returns such an error with the step's
		// own newly-dirtied tables reverted. A drift stop keeps its partial
		// changes (#5699); errors from the cursor row and later statements
		// are not covered, for the reason revertFailedStep records.
		failStep := func(stepErr error) error {
			if dirtyBeforeStep == nil || isMigrationEncodingDriftErr(stepErr) {
				return stepErr
			}
			return revertFailedStep(ctx, db, src.cursorTable, mf.name, dirtyBeforeStep, stepErr)
		}

		// Snapshot updated_at before the repair and the body can stamp it,
		// for the frozen migrations registered in updatedAtGuards (#5981);
		// nil and query-free for every other step.
		stamps, err := snapshotUpdatedAtForStep(ctx, db, src, mf.version)
		if err != nil {
			return count, failStep(fmt.Errorf("snapshotting updated_at before migration %s: %w", mf.name, err))
		}

		if err := src.preMigrationRepair(ctx, db, mf.version); err != nil {
			return count, failStep(fmt.Errorf("pre-repair for migration %s: %w", mf.name, err))
		}

		fmt.Fprintf(stderr, "Applying migration %04d: %s…\n", mf.version, humanMigrationName(mf.name))
		start := time.Now()
		// Soft warning only, by design — never turn this into a hard
		// timeout/abort. Migrations can legitimately run arbitrarily long
		// (see the initSchema comment in internal/storage/dolt/store.go,
		// e.g. migration 0047's full-table recompute); aborting mid-DDL
		// risks leaving Dolt in a partially-migrated state with no clean
		// rollback. Full scoping rationale and rejected alternatives:
		// bd show be-m65rs.
		//
		// The wrap deliberately covers the migration's own SQL body and
		// nothing else: the dirty-table snapshot and preMigrationRepair above
		// and the cursor INSERT and commitMigrationStep below all run outside
		// it, including the per-step DOLT_ADD/DOLT_COMMIT that the comment
		// further down calls the expensive, fallible part of this step on the
		// production embedded path. Widening the boundary to the whole step
		// means moving this loop's snapshot/commit ordering — the atomicity
		// contract documented on runMigrations and in commitMigrationStep
		// (#4566, #4690) — which is more risk than an observability change
		// should carry. So a wedge inside the per-step commit is still silent;
		// CHANGELOG.md scopes the user-facing promise to match.
		if err := runMigrationWithWatchdog(ctx, watchdogStderr, mf.version, humanMigrationName(mf.name), migrationWatchdogIntervalDuration(),
			func(ctx context.Context) error { return execMigrationBody(ctx, db, body) },
		); err != nil {
			return count, failStep(fmt.Errorf("migration %s: %w", mf.name, err))
		}
		// Restore before the cursor row and the per-step commit, so neither
		// the step's commit nor a later pass ever records the stamped values.
		if err := stamps.restore(ctx, db); err != nil {
			return count, failStep(fmt.Errorf("restoring updated_at after migration %s: %w", mf.name, err))
		}
		sum := sha256.Sum256(data)
		contentHash := hex.EncodeToString(sum[:])
		if _, err := db.ExecContext(ctx, "INSERT IGNORE INTO "+src.cursorTable+" (version, content_hash) VALUES (?, ?)", mf.version, contentHash); err != nil {
			return count, fmt.Errorf("recording %s in %s: %w", mf.name, src.cursorTable, err)
		}
		count++

		// commitEachStep's DOLT_ADD/DOLT_COMMIT is the expensive, fallible
		// part of this step on the production embedded path. The "done" line
		// (and its timing) must land after that commit succeeds, not before
		// it: printing "done" and then hitting a commit error would show an
		// operator a false completion, and timing that stopped before the
		// commit would understate the step's real cost. A failed commit
		// returns before either print statement below runs.
		if commitEachStep {
			if err := commitMigrationStep(ctx, db, src.cursorTable, mf.name, dirtyBeforeStep); err != nil {
				return count, fmt.Errorf("committing migration %s: %w", mf.name, err)
			}
		}
		fmt.Fprintf(stderr, "  done (%.1fs)\n", time.Since(start).Seconds())
		selected = nil

		if migrateStepFaultHook != nil {
			if err := migrateStepFaultHook(ctx, db, mf.version); err != nil {
				return count, err
			}
		}
	}
	return count, nil
}

// migrateStepFaultHook is a test-only seam. When non-nil it runs at the end of
// each applied migration step (after the step's per-step commit on the
// production path); returning an error aborts the pass, emulating a
// crash/kill/timeout mid-migration so tests can prove the retry converges.
// Production leaves it nil.
var migrateStepFaultHook func(ctx context.Context, db DBConn, version int) error

// SetMigrateStepFaultHookForTest installs fn as the per-step migration fault
// hook and returns a function that restores the previous value. Test-only.
func SetMigrateStepFaultHookForTest(fn func(ctx context.Context, db DBConn, version int) error) func() {
	prev := migrateStepFaultHook
	migrateStepFaultHook = fn
	return func() { migrateStepFaultHook = prev }
}

// SetIgnoredMigrationFilesForTest replaces the ignored series' migration
// files with wrap(embedded files) and returns a function that restores them.
// It exists so a test can append a later ignored step and drive the real pass
// through it (gastownhall/beads#7037's re-armed suffix replays every step
// above 0032, including ones not written yet). LatestIgnoredVersion keeps
// reporting the shipped series. Test-only.
func SetIgnoredMigrationFilesForTest(wrap func(fs.FS) fs.FS) func() {
	LatestIgnoredVersion()
	prev := ignoredSource.files
	ignoredSource.files = wrap(prev)
	return func() { ignoredSource.files = prev }
}

// commitMigrationStep commits one numbered migration atomically: the tables it
// newly dirtied (diffed against dirtyBeforeStep, the working set snapshotted
// before the migration ran) plus the cursor row that records it. It force-
// stages only those tables, so pre-existing writes to tables the migration did
// not touch stay in the working set, and tolerates "nothing to commit" for a
// migration whose SQL was an idempotent no-op.
//
// MigrateUp's pre-flight guard proves no table a pending migration touches
// holds uncommitted user rows before the pass runs, so every table this step
// newly dirties is the migration's own DDL/DML — safe to commit on its own.
func commitMigrationStep(ctx context.Context, db DBConn, cursorTable, migrationName string, dirtyBeforeStep map[string]dirtyTableState) error {
	dirtyAfter, err := dirtyTables(ctx, db, true)
	if err != nil {
		return err
	}
	tableSet := map[string]struct{}{cursorTable: {}}
	for table := range dirtyAfter {
		if _, wasDirty := dirtyBeforeStep[table]; wasDirty {
			continue
		}
		tableSet[table] = struct{}{}
	}
	tables := make([]string, 0, len(tableSet))
	for table := range tableSet {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	for _, table := range tables {
		if err := DrainCall(ctx, db, "CALL DOLT_ADD('-f', ?)", table); err != nil {
			return fmt.Errorf("dolt add %s: %w", table, err)
		}
	}
	if err := DrainCall(ctx, db, "CALL DOLT_COMMIT('-m', ?)", "schema: apply migration "+migrationName); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "nothing to commit") {
			return fmt.Errorf("committing migration step: %w", err)
		}
	}
	return nil
}

// revertFailedStep undoes what a main migration step that failed before its
// cursor row was attempted left in the working set: the tables that are dirty
// now but were not in dirtyBeforeStep, the snapshot runMigrations took before
// the step ran, minus the cursor table. That is the body's share of the set
// commitMigrationStep would have committed on success, so pre-existing user
// dirt is never touched. unstagePreExistingTables unstaged every pre-existing
// table at the start of the pass, so staged equals HEAD here and
// CALL DOLT_CHECKOUT('--', t) returns each table to HEAD: a table the step
// created is deleted, a table it altered or rewrote is restored (cmd/bd's
// conflict advice documents the new-table deletion). The call needs only
// EXECUTE, so the revert also runs under the least-privilege account whose
// denied statement stopped the step (#8818); it needs no DROP, which such an
// account may not hold.
//
// The step's own error is returned unchanged when the revert succeeds or has
// nothing to do: what failed is still the migration, now without its debris,
// and a later run by an account with the rights converges. When the revert
// itself fails the two are joined, the step's error first, and one log line
// names the migration, the step error and the tables left behind — visible
// even where the caller swallows the returned error (autoMigrateOnVersionBump
// in cmd/bd). The revert runs on a fresh timeout detached from the pass's
// cancellation, so a canceled or timed-out pass still cleans up after itself
// (migrationLockCleanupTimeout, as lock release does).
//
// Not covered: an error from the cursor INSERT itself. A client-side cancel
// or deadline can return an error after the server applied the row; reverting
// the body could then leave the row surviving alone, and the next pass's
// findStrandedStep would accept it and commit a cursor row whose step never
// landed. Today the same ambiguous INSERT resolves correctly, because the
// body's work is still present and commits with the row; a real no-row
// failure needs no revert here — the unrecorded-step discard in the guard
// covers its leftover shape (#8818). Drift stops never reach this function
// (#5699: a drift stop rolls nothing back); that check lives at the caller.
func revertFailedStep(ctx context.Context, db DBConn, cursorTable, migrationName string, dirtyBeforeStep map[string]dirtyTableState, stepErr error) error {
	revertCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), migrationLockCleanupTimeout)
	defer cancel()
	dirtyNow, err := dirtyTables(revertCtx, db, true)
	if err != nil {
		return joinFailedRevert(stepErr, migrationName, nil, fmt.Errorf("reading dirty tables: %w", err))
	}
	var tables []string
	for table := range dirtyNow {
		if table == cursorTable {
			continue
		}
		if _, wasDirty := dirtyBeforeStep[table]; wasDirty {
			continue
		}
		if !doltStatusTableNameRE.MatchString(table) {
			return joinFailedRevert(stepErr, migrationName, nil, fmt.Errorf("unsafe dolt status table name %q", table))
		}
		tables = append(tables, table)
	}
	if len(tables) == 0 {
		return stepErr
	}
	sort.Strings(tables)
	query, args := doltCheckoutTablesSQL(tables)
	if err := DrainCall(revertCtx, db, query, args...); err != nil {
		return joinFailedRevert(stepErr, migrationName, tables, err)
	}
	return stepErr
}

// joinFailedRevert is revertFailedStep's failure path: the step's own error
// stays first (errors.Is and errors.As still find it), the revert failure is
// joined after it, and one log line records the tables left behind, the
// precedent finishStrandedStep sets for state the pass could not put right.
func joinFailedRevert(stepErr error, migrationName string, tables []string, revertErr error) error {
	left := strings.Join(tables, ", ")
	if left == "" {
		left = "unknown tables"
	}
	log.Printf("schema migration: reverting failed migration %s left the working set dirty (%s): %v",
		migrationName, left, stepErr)
	return errors.Join(stepErr, fmt.Errorf("reverting migration %s: %w", migrationName, revertErr))
}

// doltCheckoutTablesSQL builds CALL DOLT_CHECKOUT('--', ?, …) for tables,
// which returns each table to HEAD in the working set. The '--' separator is
// mandatory: without it a table whose name matches a branch switches the
// session's branch instead of discarding the table's working changes.
func doltCheckoutTablesSQL(tables []string) (string, []any) {
	var b strings.Builder
	b.WriteString("CALL DOLT_CHECKOUT('--'")
	args := make([]any, 0, len(tables))
	for _, table := range tables {
		b.WriteString(", ?")
		args = append(args, table)
	}
	b.WriteString(")")
	return b.String(), args
}
