package schema

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/testutil"
)

func TestPendingMigrationDirtyTablesDetectsMigration0043Dependencies(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	expectCursorProbe(mock, "schema_migrations", true)
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(version\), 0\) FROM schema_migrations`).
		WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(42))

	touched, err := mainSource.pendingMigrationDirtyTables(context.Background(), db, map[string]dirtyTableState{
		"dependencies": {},
	})
	if err != nil {
		t.Fatalf("pendingMigrationDirtyTables: %v", err)
	}
	if len(touched) != 1 || touched[0] != "dependencies" {
		t.Fatalf("touched = %v, want [dependencies]", touched)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestMigrateUpReturnsDirtyTablesErrorForPreExistingDirtyTable exercises the
// full MigrateUp pre-flight guard (gastownhall/beads#4566): a pre-existing
// dirty `dependencies` table collides with pending migration 0043, which
// alters it (confirmed against the real migration content by
// TestPendingMigrationDirtyTablesDetectsMigration0043Dependencies above).
// MigrateUp must report this with the typed *DirtyTablesError so
// working-set-reconcile opens can detect it via errors.As and skip the
// migration instead of failing outright.
func TestMigrateUpReturnsDirtyTablesErrorForPreExistingDirtyTable(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// MigrateUp re-asserts the canonical dolt_ignore patterns before anything
	// else (GH#4378); the rows changed, so a scoped commit lands before the
	// pass runs (#4566: the seed must not ride the per-step pass commits).
	expectIgnorePatternSeed(mock, 42)
	// #4356: the open-time untrack reconcile runs right after the seed and
	// before the no-work short-circuit. On a healthy database it is three reads
	// and no writes.
	expectIgnoredCursorHealNoop(mock)
	// migrationWorkNeeded: mainSource.atLatest reads the current cursor; v42
	// is behind LatestVersion(), so the || short-circuits before checking
	// ignoredSource.atLatest or the content-hash/backfill probes.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", 42)

	// The pass reads @@dolt_transaction_commit before its first write (#4470).
	expectTransactionCommitRead(mock, 0)
	// dirtyTables(ctx, db, false): `dependencies` has an uncommitted, unstaged
	// change in the working set.
	expectDirtyDoltStatusRow(mock, "dependencies", false)
	// The seed changed rows, so it is committed scoped+labeled right after
	// pre-existing tables are unstaged, before the dirty-table guards run.
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_ADD('dolt_ignore')")).
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(regexp.QuoteMeta("CALL DOLT_COMMIT('-m', 'schema: seed dolt_ignore patterns', '--skip-empty')")).
		WillReturnRows(sqlmock.NewRows([]string{"hash"}))
	// committableDirtyTables -> dirtyTables(ctx, db, true): same dirty state.
	expectDirtyDoltStatusRow(mock, "dependencies", false)

	// MigrateUp now captures the pre-pass main cursor up front (it drives the
	// aux-rekey dirtyBefore exemption); v42 (behind latest) is read here.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", 42)
	// auxRekeyExemptTables reads the ignored cursor to see which passes' markers
	// are pending, then each pass's clone-local re-key state. This mocked world
	// has no ignored cursor table and no local_metadata, so every read stops at
	// its existence probe and nothing aux is exempted — and `dependencies` is
	// not an aux table anyway, so it stays in dirtyBefore.
	expectCursorProbe(mock, "ignored_schema_migrations", false)
	for range auxRekeyPasses {
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}

	// pendingMigrationDirtyTables re-reads the current version and finds
	// migration 0043 touches the dirty `dependencies` table.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", 42)
	// The ignored series is intersected before either series migrates
	// (#5816); with no ignored cursor table its read stops at the probe.
	expectCursorProbe(mock, "ignored_schema_migrations", false)

	_, err = MigrateUp(context.Background(), db)
	if err == nil {
		t.Fatal("MigrateUp() error = nil, want *DirtyTablesError")
	}
	var dirtyErr *DirtyTablesError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("MigrateUp() error = %v (%T), want *DirtyTablesError", err, err)
	}
	if len(dirtyErr.Tables) != 1 || dirtyErr.Tables[0] != "dependencies" {
		t.Fatalf("DirtyTablesError.Tables = %v, want [dependencies]", dirtyErr.Tables)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// expectTransactionCommitRead mocks the migration pass's read of the session's
// @@dolt_transaction_commit (#4470). A value of 0 issues no SET.
func expectTransactionCommitRead(mock sqlmock.Sqlmock, value int) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@SESSION.dolt_transaction_commit")).
		WillReturnRows(sqlmock.NewRows([]string{"@@SESSION.dolt_transaction_commit"}).AddRow(value))
}

// expectDirtyDoltStatusRow mocks a dolt_status query returning a single dirty
// table row. The regex matches both the plain and dolt_ignore-filtered forms
// of the dirtyTables query (see lock_test.go's expectDoltStatusRows).
func expectDirtyDoltStatusRow(mock sqlmock.Sqlmock, table string, staged bool) {
	mock.ExpectQuery("(?s)SELECT s\\.table_name, s\\.staged\\s+FROM dolt_status s").
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}).AddRow(table, staged))
}

func TestIgnoredPendingMigrationDirtyTablesDetectsWispDependencies(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	expectCursorProbe(mock, "ignored_schema_migrations", true)
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(version\), 0\) FROM ignored_schema_migrations`).
		WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(2))
	expectIgnoredSentinelProbes(mock, true)

	touched, err := ignoredSource.pendingMigrationDirtyTables(context.Background(), db, map[string]dirtyTableState{
		"wisp_dependencies": {},
	})
	if err != nil {
		t.Fatalf("pendingMigrationDirtyTables: %v", err)
	}
	if len(touched) != 1 || touched[0] != "wisp_dependencies" {
		t.Fatalf("touched = %v, want [wisp_dependencies]", touched)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestMigrateUpRefusesIgnoredPendingDirtyTableBeforeMainMigrations pins the
// #5816/#5168 refusal ordering: the ignored series' pending intersection
// reads after the main series' preflight and refuses, typed, BEFORE any
// numbered migration runs. The dirty `child_counters` table is untouched by
// every pending main migration (the mocked cursor sits at 0061, and nothing
// from 0062 on alters it) but touched by the ignored series' 0002, whose
// DELETE runs inside a PREPARE string the raw-text scan must still attribute
// to the table. With the ignored cursor table absent, every ignored
// migration is pending, so the ignored intersection alone refuses — naming
// only `child_counters` — and the pass issues no statement beyond its reads:
// sqlmock's ordered expectations fail the next statement that is not the
// deferred dolt_transaction_commit restoration, so met expectations prove
// no migration write (DDL or cursor INSERT) happened before the refusal. The
// suspend/restore pair additionally pins that the refusal unwinds through
// the #4470 restoration.
func TestMigrateUpRefusesIgnoredPendingDirtyTableBeforeMainMigrations(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("pin mock connection: %v", err)
	}
	defer conn.Close()

	cursor := eventsFlipVersion - 1

	expectIgnorePatternSeedNoop(mock, cursor)
	expectIgnoredCursorHealNoop(mock)
	// migrationWorkNeeded: main cursor behind -> work needed (short-circuits
	// before the ignored series is consulted).
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", cursor)
	expectTransactionCommitSuspend(mock, 1)
	// dirtyBeforeAll, then committableDirtyTables: `child_counters` dirty in
	// the working set, never staged, and never one of the ignored names.
	expectDirtyDoltStatusRow(mock, "child_counters", false)
	expectDirtyDoltStatusRow(mock, "child_counters", false)
	// The pre-pass main cursor (drives the aux-rekey dirtyBefore exemption).
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", cursor)
	// auxRekeyExemptTables: no ignored cursor table, no local_metadata, so
	// nothing is exempted and the dirty table stays in dirtyBefore.
	expectCursorProbe(mock, "ignored_schema_migrations", false)
	for range auxRekeyPasses {
		mock.ExpectQuery(`SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES`).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}
	// Main intersection: cursor read (the flow's last read before the ignored
	// series' own intersection below), nothing touching `child_counters`.
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", cursor)
	// Ignored intersection: no ignored cursor table, so its read stops at the
	// existence probe; the pending ignored 0002 (DELETE FROM child_counters,
	// inside a PREPARE string) refuses.
	expectCursorProbe(mock, "ignored_schema_migrations", false)
	// The deferred dolt_transaction_commit restoration is the refused flow's
	// last statement — nothing between it and the refusal wrote.
	expectTransactionCommitRestore(mock, 1, nil)

	applied, err := MigrateUp(ctx, conn)
	if applied != 0 {
		t.Fatalf("MigrateUp() applied = %d, want 0 (no numbered migration runs)", applied)
	}
	var dirtyErr *DirtyTablesError
	if !errors.As(err, &dirtyErr) {
		t.Fatalf("MigrateUp() error = %v (%T), want *DirtyTablesError", err, err)
	}
	if len(dirtyErr.Tables) != 1 || dirtyErr.Tables[0] != "child_counters" {
		t.Fatalf("DirtyTablesError.Tables = %v, want [child_counters]", dirtyErr.Tables)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestMigrationSQLTouchesTableStatementForms(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want bool
	}{
		{
			name: "rename table source",
			sql:  "RENAME TABLE dependencies TO old_dependencies",
			want: true,
		},
		{
			name: "rename table target",
			sql:  "RENAME TABLE old_dependencies TO dependencies",
			want: true,
		},
		{
			name: "create index on table",
			sql:  "CREATE INDEX idx_dep_type ON dependencies (type)",
			want: true,
		},
		{
			name: "create unique index on quoted table",
			sql:  "CREATE UNIQUE INDEX idx_dep_type ON `dependencies` (type)",
			want: true,
		},
		{
			name: "create view named table",
			sql:  "CREATE OR REPLACE VIEW dependencies AS SELECT 1",
			want: true,
		},
		{
			name: "select only",
			sql:  "SELECT * FROM dependencies",
			want: false,
		},
		{
			name: "unrelated ddl",
			sql:  "ALTER TABLE comments ADD COLUMN reviewed_at DATETIME",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := migrationSQLTouchesTable(tt.sql, "dependencies"); got != tt.want {
				t.Fatalf("migrationSQLTouchesTable(%q) = %v, want %v", tt.sql, got, tt.want)
			}
		})
	}
}

func TestCheckNoDuplicateVersionsPanicsWithBothFilenames(t *testing.T) {
	files := []migrationFile{
		{version: 7, name: "0007_create_metadata.up.sql"},
		{version: 12, name: "0012_create_routes.up.sql"},
		{version: 7, name: "0007_create_duplicate.up.sql"},
	}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic on duplicate version, got none")
		}
		msg, ok := r.(string)
		if !ok {
			t.Fatalf("expected string panic, got %T: %v", r, r)
		}
		for _, want := range []string{
			"duplicate migration version 7",
			"0007_create_metadata.up.sql",
			"0007_create_duplicate.up.sql",
			"renumber one before commit",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("panic message %q missing expected substring %q", msg, want)
			}
		}
	}()
	checkNoDuplicateVersions(files)
}

// TestGoEmbedMigrationSourcesHaveNoDuplicateVersions runs discovery over the
// real embedded migration tree for both sources. list() panics on duplicate
// numeric prefixes — at runtime that panic fires at store open, before any
// command's RunE, so a duplicate bricks every bd command. Tests that read a
// migration's SQL file directly bypass list() and cannot catch this; this
// discovery-level check makes the whole failure class fail in CI instead.
func TestGoEmbedMigrationSourcesHaveNoDuplicateVersions(t *testing.T) {
	for _, src := range []migrationSource{mainSource, ignoredSource} {
		files := src.list() // panics on duplicate versions
		if len(files) == 0 {
			t.Errorf("migrationSource(%s).list() returned no migrations", src.dir)
		}
	}
}

func TestDirtyTableSignatureRejectsUnsafeTableName(t *testing.T) {
	_, err := dirtyTableSignature(context.Background(), nil, "issues'); SELECT 1; --")
	if err == nil {
		t.Fatal("expected unsafe table name error")
	}
	if !strings.Contains(err.Error(), "unsafe dolt status table name") {
		t.Fatalf("error = %v, want unsafe table name context", err)
	}
}

func TestMigration0035HandlesLegacyWispDependenciesShape(t *testing.T) {
	upSQL, err := os.ReadFile("migrations/0035_migrate_infra_to_wisps.up.sql")
	if err != nil {
		t.Fatalf("read 0035 up migration: %v", err)
	}
	downSQL, err := os.ReadFile("migrations/0035_migrate_infra_to_wisps.down.sql")
	if err != nil {
		t.Fatalf("read 0035 down migration: %v", err)
	}

	up := string(upSQL)
	for _, want := range []string{
		"@has_split_wisp_dependencies",
		"INSERT IGNORE INTO wisp_dependencies (issue_id, depends_on_id, type, created_at, created_by, metadata, thread_id)",
		"INSERT IGNORE INTO wisp_dependencies (issue_id, depends_on_issue_id, depends_on_wisp_id, depends_on_external, type, created_at, created_by, metadata, thread_id)",
	} {
		if !strings.Contains(up, want) {
			t.Fatalf("0035 up migration missing legacy/split branch marker %q", want)
		}
	}

	down := string(downSQL)
	for _, want := range []string{
		"@has_split_wisp_dependencies",
		"SELECT issue_id, depends_on_id, type, created_at, created_by, metadata, thread_id FROM wisp_dependencies",
		"SELECT issue_id, COALESCE(depends_on_issue_id, depends_on_wisp_id, depends_on_external), type, created_at, created_by, metadata, thread_id FROM wisp_dependencies",
	} {
		if !strings.Contains(down, want) {
			t.Fatalf("0035 down migration missing legacy/split branch marker %q", want)
		}
	}
}

func TestMigration0053RepairsRigWispsShape(t *testing.T) {
	sql, err := os.ReadFile("migrations/0053_repair_rig_wisps.up.sql")
	if err != nil {
		t.Fatalf("read 0053 up migration: %v", err)
	}

	body := string(sql)
	for _, want := range []string{
		"@has_wisps",
		"INFORMATION_SCHEMA.TABLES",
		"INSERT IGNORE INTO issues",
		"FROM wisps WHERE issue_type = ''rig''",
		"SET ephemeral = 0",
		"INSERT IGNORE INTO dependencies",
		"FROM wisp_dependencies wd",
		"REPLACE INTO dependencies",
		"REPLACE INTO wisp_dependencies",
		"wisp_child_counters",
		"INSERT IGNORE INTO child_counters",
		"UPDATE child_counters",
		"DELETE FROM wisps WHERE issue_type = ''rig''",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("0053 migration missing rig repair marker %q", want)
		}
	}
}

func TestEnsureIssuesRigColumnsAddsOnlyMissing(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// #4502: issues tables bootstrapped before the rig/agent columns landed
	// in 0001 reach v52 without them; the 0053 pre-repair must add exactly
	// the missing ones. Simulate hook_bead present, the other five absent.
	countQuery := `SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS`
	mock.ExpectQuery(countQuery).WithArgs("issues", "hook_bead").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	for _, col := range []struct{ name, ddl string }{
		{"role_bead", "ALTER TABLE issues ADD COLUMN role_bead VARCHAR\\(255\\) DEFAULT ''"},
		{"agent_state", "ALTER TABLE issues ADD COLUMN agent_state VARCHAR\\(32\\) DEFAULT ''"},
		{"last_activity", "ALTER TABLE issues ADD COLUMN last_activity DATETIME"},
		{"role_type", "ALTER TABLE issues ADD COLUMN role_type VARCHAR\\(32\\) DEFAULT ''"},
		{"rig", "ALTER TABLE issues ADD COLUMN rig VARCHAR\\(255\\) DEFAULT ''"},
	} {
		mock.ExpectQuery(countQuery).WithArgs("issues", col.name).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
		mock.ExpectExec(col.ddl).WillReturnResult(sqlmock.NewResult(0, 0))
	}

	if err := ensureIssuesRigColumns(context.Background(), db); err != nil {
		t.Fatalf("ensureIssuesRigColumns: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestEnsureWispsLateColumns pins the #6080 pre-0053 repair: it probes the
// wisps table, then each late column in order, and adds only the missing ones
// with the exact 0023/0027 definitions. sqlmock matches calls in order and
// fails on any unexpected exec, so each case's expectation list is the full
// statement sequence.
func TestEnsureWispsLateColumns(t *testing.T) {
	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	exactExec := func(sql string) string { return "^" + regexp.QuoteMeta(sql) + "$" }
	count := func(n int) *sqlmock.Rows { return sqlmock.NewRows([]string{"c"}).AddRow(n) }
	driverErr := errors.New("driver: boom")

	cases := []struct {
		name    string
		expect  func(sqlmock.Sqlmock)
		wantErr string
	}{
		{
			// AC-5: no wisps table. 0053 skips every wisps statement then,
			// so the repair stops after the table probe: no column probe,
			// CREATE or ALTER.
			name: "wisps_absent",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(tableQuery).WithArgs("wisps").WillReturnRows(count(0))
			},
		},
		{
			// AC-4: a fresh store, or a second call right after a repair:
			// three probes and no ALTER.
			name: "both_present",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(tableQuery).WithArgs("wisps").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "no_history").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "started_at").WillReturnRows(count(1))
			},
		},
		{
			// The 2026-04 WispsTableSchema shape, and the re-entry after a
			// kill between the two ALTERs: only started_at is added.
			name: "started_at_missing",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(tableQuery).WithArgs("wisps").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "no_history").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "started_at").WillReturnRows(count(0))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN started_at DATETIME")).
					WillReturnResult(sqlmock.NewResult(0, 0))
			},
		},
		{
			name: "both_missing",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(tableQuery).WithArgs("wisps").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "no_history").WillReturnRows(count(0))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN no_history TINYINT(1) DEFAULT 0")).
					WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "started_at").WillReturnRows(count(0))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN started_at DATETIME")).
					WillReturnResult(sqlmock.NewResult(0, 0))
			},
		},
		{
			name: "alter_error",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(tableQuery).WithArgs("wisps").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "no_history").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "started_at").WillReturnRows(count(0))
				mock.ExpectExec(exactExec("ALTER TABLE wisps ADD COLUMN started_at DATETIME")).
					WillReturnError(driverErr)
			},
			wantErr: "adding wisps.started_at for migration 0053",
		},
		{
			name: "probe_error",
			expect: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(tableQuery).WithArgs("wisps").WillReturnRows(count(1))
				mock.ExpectQuery(columnQuery).WithArgs("wisps", "no_history").WillReturnError(driverErr)
			},
			wantErr: "checking wisps.no_history",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failOnSwallowedAdvisory(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()
			tc.expect(mock)

			err = ensureWispsLateColumns(context.Background(), db)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ensureWispsLateColumns: %v", err)
				}
			} else {
				if !errors.Is(err, driverErr) {
					t.Fatalf("ensureWispsLateColumns error = %v, want it to wrap %v", err, driverErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ensureWispsLateColumns error = %q, want it to contain %q", err, tc.wantErr)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
		})
	}
}

func TestEnsureWispDependenciesSplitTargetsAddsMissingAndBackfills(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	mock.ExpectQuery(tableQuery).WithArgs("wisp_dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	ddlByColumn := map[string]string{
		"depends_on_issue_id": "ALTER TABLE wisp_dependencies ADD COLUMN depends_on_issue_id VARCHAR\\(255\\) NULL",
		"depends_on_wisp_id":  "ALTER TABLE wisp_dependencies ADD COLUMN depends_on_wisp_id VARCHAR\\(255\\) NULL",
		"depends_on_external": "ALTER TABLE wisp_dependencies ADD COLUMN depends_on_external VARCHAR\\(255\\) NULL",
	}
	for _, col := range []string{"depends_on_issue_id", "depends_on_wisp_id", "depends_on_external"} {
		mock.ExpectQuery(columnQuery).WithArgs("wisp_dependencies", col).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
		mock.ExpectExec(ddlByColumn[col]).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	mock.ExpectQuery(columnQuery).WithArgs("wisp_dependencies", "depends_on_id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	// The wisp and issue cases test the target with IN (SELECT ...) rather
	// than joining wisps or issues, which would stamp the joined rows'
	// updated_at (gastownhall/beads#5981).
	for _, update := range []string{
		`UPDATE wisp_dependencies SET depends_on_external = depends_on_id`,
		`UPDATE wisp_dependencies SET depends_on_wisp_id = depends_on_id WHERE .* AND depends_on_id IN \(SELECT id FROM wisps\)$`,
		`UPDATE wisp_dependencies SET depends_on_issue_id = depends_on_id WHERE .* AND depends_on_id IN \(SELECT id FROM issues\)$`,
		`UPDATE wisp_dependencies SET depends_on_external = depends_on_id WHERE depends_on_external IS NULL`,
	} {
		mock.ExpectExec(update).WillReturnResult(sqlmock.NewResult(0, 1))
	}

	if err := ensureWispDependenciesSplitTargets(context.Background(), db); err != nil {
		t.Fatalf("ensureWispDependenciesSplitTargets: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestPreMigrationRepairScopedToMain0053(t *testing.T) {
	// The repair must not fire for other versions or for the ignored source
	// (whose cursor table differs); nil DB proves no queries are attempted.
	if err := mainSource.preMigrationRepair(context.Background(), nil, 52); err != nil {
		t.Fatalf("main v52 repair = %v, want nil no-op", err)
	}
	if err := ignoredSource.preMigrationRepair(context.Background(), nil, 53); err != nil {
		t.Fatalf("ignored v53 repair = %v, want nil no-op", err)
	}
}

func TestPreMigrationRepairScopedToMain0047(t *testing.T) {
	// #4695/#4176: the repair must not fire for other versions or for the
	// ignored source; nil DB proves no queries are attempted.
	if err := mainSource.preMigrationRepair(context.Background(), nil, 46); err != nil {
		t.Fatalf("main v46 repair = %v, want nil no-op", err)
	}
	if err := ignoredSource.preMigrationRepair(context.Background(), nil, 47); err != nil {
		t.Fatalf("ignored v47 repair = %v, want nil no-op", err)
	}
}

func TestPreMigrationRepairDispatchesMain47ToWispTableRepair(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS wisps`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(tableQuery).WithArgs("wisp_dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS wisp_dependencies`).WillReturnResult(sqlmock.NewResult(0, 0))

	if err := mainSource.preMigrationRepair(context.Background(), db, 47); err != nil {
		t.Fatalf("main v47 repair: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// TestRunMigrationsSnapshotsDirtyTablesBeforeRepairSoRepairMutationsCommitAtomically
// is the atomicity fix for the finding-#6 gap: preMigrationRepair (which can
// itself mutate a synced table, e.g. ensureDependenciesIDColumn's ALTERs on
// `dependencies`) must run AFTER the per-step "before" dirty-table snapshot,
// not before it -- otherwise the repair's own mutation is misclassified as
// pre-existing dirt to exclude from this step's commit, and a process killed
// between this step and the pass's later commits would leave history
// claiming the migration applied while the repaired table's change was never
// durably recorded (and the version-gated repair hook can never re-run to
// fix it, since its version is no longer pending).
//
// sqlmock enforces in-order call matching by default, so the exact sequence
// registered below IS the assertion: if runMigrations snapshotted dirty
// tables AFTER calling preMigrationRepair (the pre-fix order), the "before"
// dirtyTables query below would run too late (after the repair's ADD COLUMN
// /MODIFY/ADD PRIMARY KEY execs it's supposed to precede) and this test would
// fail with an out-of-order-call error, not a silent pass.
//
// This is a Go-level proof of the call ordering, not a live Dolt dirty/staged
// commit -- that end-to-end proof belongs in
// internal/storage/embeddeddolt (cgo-gated, see TestEmbeddedMigrateRepairedDependenciesIDColumnCommitsAtomicallyWithVersion53_4690).
func TestRunMigrationsSnapshotsDirtyTablesBeforeRepairSoRepairMutationsCommitAtomically(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	dirtyStatusQuery := `(?s)SELECT s\.table_name, s\.staged\s+FROM dolt_status s\s+WHERE NOT EXISTS`
	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`

	// 1. The "before" snapshot: this step's own repair has not run yet, so
	// nothing is dirty.
	mock.ExpectQuery(dirtyStatusQuery).
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}))

	// 2. The updated_at guard snapshots 0053's restore target (issues, with
	// the ephemeral flag the body sets) and move source (wisps, absent here)
	// BEFORE the repair can touch them.
	guardExpectColumns(mock, "issues", "id", "updated_at", "ephemeral")
	mock.ExpectQuery(`SELECT id, updated_at, ephemeral FROM issues ORDER BY id`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "updated_at", "ephemeral"}).AddRow("bd-1", "2025-03-01 09:30:00", 1))
	guardExpectAbsentTable(mock)

	// 3. preMigrationRepair(53): ensureIssuesRigColumns (all present, no
	// exec), ensureWispsLateColumns (wisps absent, no-op),
	// ensureWispDependenciesSplitTargets (table absent, no-op), then
	// ensureDependenciesIDColumn actually mutating `dependencies`.
	for _, col := range []string{"hook_bead", "role_bead", "agent_state", "last_activity", "role_type", "rig"} {
		mock.ExpectQuery(columnQuery).WithArgs("issues", col).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	}
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectQuery(tableQuery).WithArgs("wisp_dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectQuery(columnQuery).WithArgs("dependencies", "id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE dependencies ADD COLUMN id CHAR\(36\) NULL`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`(?s)SELECT issue_id, depends_on_issue_id, depends_on_wisp_id, depends_on_external\s+FROM dependencies\s+WHERE id IS NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"issue_id", "depends_on_issue_id", "depends_on_wisp_id", "depends_on_external"}))
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM dependencies WHERE id IS NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	keyColumnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.KEY_COLUMN_USAGE.*TABLE_NAME = \? AND COLUMN_NAME = \? AND CONSTRAINT_NAME = 'PRIMARY'`
	mock.ExpectQuery(keyColumnQuery).WithArgs("dependencies", "id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE dependencies MODIFY COLUMN id CHAR\(36\) NOT NULL`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	tableConstraintQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLE_CONSTRAINTS.*TABLE_NAME = \? AND CONSTRAINT_TYPE = 'PRIMARY KEY'`
	mock.ExpectQuery(tableConstraintQuery).WithArgs("dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE dependencies ADD PRIMARY KEY \(id\)`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	// 4. Migration 0053's own frozen SQL; the guard then restores the row
	// the body flipped and stamped (compare-and-swap on the stamped value),
	// and checks its joinStamped wisps (absent here), BEFORE the cursor row
	// is recorded.
	mock.ExpectExec(`SET FOREIGN_KEY_CHECKS = 0`).WillReturnResult(sqlmock.NewResult(0, 0))
	guardExpectColumns(mock, "issues", "id", "updated_at", "ephemeral")
	mock.ExpectQuery(`SELECT id, updated_at, ephemeral FROM issues ORDER BY id`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "updated_at", "ephemeral"}).AddRow("bd-1", "2026-11-02 04:00:00", 0))
	mock.ExpectExec(guardRestoreSQL("issues", 1)).
		WithArgs(guardRestoreArgs(guardRestoreRow{"bd-1", "2025-03-01 09:30:00", "2026-11-02 04:00:00"})...).
		WillReturnResult(sqlmock.NewResult(0, 1))
	guardExpectAbsentTable(mock)
	mock.ExpectExec(`INSERT IGNORE INTO schema_migrations`).WithArgs(53, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// 5. commitMigrationStep's "after" snapshot sees `dependencies` dirty --
	// from the repair's own ALTERs above, now correctly attributed to THIS
	// step because the "before" snapshot in (1) predates them -- so it gets
	// force-added alongside the cursor table and committed in the same call.
	mock.ExpectQuery(dirtyStatusQuery).
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}).AddRow("dependencies", false))
	mock.ExpectQuery(`CALL DOLT_ADD\('-f', \?\)`).WithArgs("dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(`CALL DOLT_ADD\('-f', \?\)`).WithArgs("schema_migrations").
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(`CALL DOLT_COMMIT`).
		WillReturnRows(sqlmock.NewRows([]string{"hash"}))

	applied, err := runMigrations(context.Background(), db, mainSource, 52, 53, true)
	if err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	if applied != 1 {
		t.Fatalf("runMigrations applied = %d, want 1", applied)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations (ordering mismatch would surface here): %v", err)
	}
}

func TestEnsureWispTablesForMigration0047CreatesMissingTables(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// #4695/#4176: a clone whose main cursor arrives at 0047 with the wisp
	// tables entirely absent (dolt_ignore'd, never synced) must have them
	// created at the canonical shape before 0047's frozen recompute runs.
	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS wisps \(`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(tableQuery).WithArgs("wisp_dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS wisp_dependencies \(`).WillReturnResult(sqlmock.NewResult(0, 0))

	if err := ensureWispTablesForMixedBlockedRecompute(context.Background(), db); err != nil {
		t.Fatalf("ensureWispTablesForMixedBlockedRecompute: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestEnsureWispTablesForMigration0047DelegatesSplitTargetRepairWhenWispDependenciesExists(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	// wisps already exists: skip creating it.
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	// wisp_dependencies already exists too: delegate to the same split-target
	// repair migration 0053 relies on, rather than recreating it.
	mock.ExpectQuery(tableQuery).WithArgs("wisp_dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	mock.ExpectQuery(tableQuery).WithArgs("wisp_dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	for _, col := range []string{"depends_on_issue_id", "depends_on_wisp_id", "depends_on_external"} {
		mock.ExpectQuery(columnQuery).WithArgs("wisp_dependencies", col).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	}
	// The legacy source column is already gone: a prior pass finished the
	// backfill (or this database never had it), so there is nothing left to
	// re-run and the repair no-ops here.
	mock.ExpectQuery(columnQuery).WithArgs("wisp_dependencies", "depends_on_id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))

	if err := ensureWispTablesForMixedBlockedRecompute(context.Background(), db); err != nil {
		t.Fatalf("ensureWispTablesForMixedBlockedRecompute: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestPreMigrationRepairScopedToIgnored15(t *testing.T) {
	// The repair must not fire for other versions or for the main source
	// (whose cursor table differs); nil DB proves no queries are attempted.
	if err := ignoredSource.preMigrationRepair(context.Background(), nil, 14); err != nil {
		t.Fatalf("ignored v14 repair = %v, want nil no-op", err)
	}
	if err := mainSource.preMigrationRepair(context.Background(), nil, 15); err != nil {
		t.Fatalf("main v15 repair = %v, want nil no-op", err)
	}
}

func TestPreMigrationRepairDispatchesIgnored15ToWispIsBlockedRepair(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	indexQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.STATISTICS.*TABLE_NAME = \? AND INDEX_NAME = \?`

	// wisps exists (id/status present) but is_blocked never landed, and its
	// index is missing too.
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	mock.ExpectQuery(columnQuery).WithArgs("wisps", "is_blocked").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE wisps ADD COLUMN is_blocked TINYINT\(1\) NOT NULL DEFAULT 0`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(indexQuery).WithArgs("wisps", "idx_wisps_is_blocked").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`CREATE INDEX idx_wisps_is_blocked ON wisps\(is_blocked, status\)`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := ignoredSource.preMigrationRepair(context.Background(), db, 15); err != nil {
		t.Fatalf("ignored v15 repair: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestEnsureWispIsBlockedForRecomputeNoopsWhenWispsAbsent(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// A clone whose ignored/0001 has not yet materialized wisps in this
	// pass: the repair takes its early no-op branch rather than attempt to
	// ALTER a table that does not exist. That is NOT because an absent wisps
	// table is harmless to the pending recompute -- ignored/0007 and 0015's
	// own unguarded "UPDATE wisps SET is_blocked = ..." both fail outright
	// with a table-not-found error if wisps is genuinely missing when they
	// run. The no-op is safe here only because it is never reached with
	// wisps absent in a real pass: ignored/0001 (or the cursor-reality
	// repair, cursorRealityFloor, when the cursor and schema
	// disagree) always materializes wisps before the pass advances this far.
	// This test exercises the repair function in isolation and is not a
	// claim that 0007/0015 tolerate a missing wisps table.
	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))

	if err := ensureWispIsBlockedForRecompute(context.Background(), db); err != nil {
		t.Fatalf("ensureWispIsBlockedForRecompute: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestEnsureWispIsBlockedForRecomputeNoopsWhenAlreadyPresent(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// The common (non-drifted) path: a clone that ran ignored/0006 normally
	// already has both the column and its index, so the repair issues no
	// ALTER or CREATE INDEX -- matching ignored/0006's own guard being a
	// no-op here.
	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	indexQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.STATISTICS.*TABLE_NAME = \? AND INDEX_NAME = \?`
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	mock.ExpectQuery(columnQuery).WithArgs("wisps", "is_blocked").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	mock.ExpectQuery(indexQuery).WithArgs("wisps", "idx_wisps_is_blocked").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))

	if err := ensureWispIsBlockedForRecompute(context.Background(), db); err != nil {
		t.Fatalf("ensureWispIsBlockedForRecompute: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// wispIsBlockedDriftDB models the drift shape ensureWispIsBlockedForRecompute
// repairs: a wisps table that exists but is missing is_blocked. Unlike a
// loose fake that accepts any statement merely mentioning "is_blocked", this
// one verifies every ExecContext call it receives byte-for-byte against what
// the repair and the pending migration are actually supposed to send: the
// two guarded DDL statements must match ignored/0006's own SQL exactly (the
// same literal strings ensureWispIsBlockedColumn/ensureWispIsBlockedIndex
// issue), the migration body must match the pending file's real embedded
// bytes (read via IgnoredMigrationSQL, so a change to the shipped file
// changes what this test expects too, rather than silently going stale), and
// the cursor-row INSERT must record the exact version this test bounds
// runMigrations to. Anything else reaching ExecContext fails the test
// immediately via t.Fatalf instead of silently succeeding -- unrecognized
// SQL and a wrong cursor version are exactly the two failure modes a
// rubber-stamp fake would hide. QueryRowContext delegates to a real *sql.DB
// (backed by sqlmock, purely for genuine *sql.Row Scan semantics) so
// schemaTableExists/schemaColumnExists/schemaIndexExists behave exactly as
// they would against a live engine; see wispsAbsentDB above for the same
// technique.
type wispIsBlockedDriftDB struct {
	t                 *testing.T
	real              *sql.DB
	mock              sqlmock.Sqlmock
	cursorTable       string
	migrationBody     string
	wantCursorVersion int

	hasIsBlockedColumn bool
	hasIsBlockedIndex  bool
	bodyExecuted       bool
	cursorInserted     bool
}

// wispIsBlockedColumnDDL / wispIsBlockedIndexDDL are the exact statements
// ensureWispIsBlockedColumn / ensureWispIsBlockedIndex issue -- ignored/0006's
// own ADD COLUMN and CREATE INDEX, translated to Go. wispIsBlockedDriftDB's
// ExecContext matches against these literal strings, so a future drift
// between the repair's SQL and 0006's shipped SQL fails this test byte-for-
// byte instead of passing under a substring check.
const (
	wispIsBlockedColumnDDL = "ALTER TABLE wisps ADD COLUMN is_blocked TINYINT(1) NOT NULL DEFAULT 0"
	wispIsBlockedIndexDDL  = "CREATE INDEX idx_wisps_is_blocked ON wisps(is_blocked, status)"
)

// newWispIsBlockedDriftDB builds a drift DB bounded to one pending ignored
// migration file (migrationFile, e.g.
// "0015_recompute_null_gate_wisp_is_blocked.up.sql") at wantCursorVersion
// (its numeric version). TestIgnored15RecomputeHardFailsWithoutIsBlockedRepair
// and TestIgnored7RecomputeHardFailsWithoutIsBlockedRepair below share this
// helper for the {ignored_schema_migrations, 15} and {..., 7} registrations
// respectively; only the pending file and version differ between them. The
// returned sqlmock.Sqlmock is exposed via (*wispIsBlockedDriftDB).
// expectationsWereMet so callers can assert it was fully consumed -- but
// only after confirming runMigrations itself succeeded, since an
// unregistered repair never issues the three INFORMATION_SCHEMA probes
// below and would otherwise report a second, unrelated "unmet
// expectations" failure on top of the real one.
func newWispIsBlockedDriftDB(t *testing.T, migrationFile string, wantCursorVersion int) *wispIsBlockedDriftDB {
	t.Helper()
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tableQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	indexQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.STATISTICS.*TABLE_NAME = \? AND INDEX_NAME = \?`
	mock.ExpectQuery(tableQuery).WithArgs("wisps").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	mock.ExpectQuery(columnQuery).WithArgs("wisps", "is_blocked").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectQuery(indexQuery).WithArgs("wisps", "idx_wisps_is_blocked").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))

	// The body the runner executes: the frozen bytes, or for ignored/0015
	// those bytes with its registered execution plan applied (#6520).
	body, err := ignoredSource.plannedMigrationSQL(migrationFile)
	if err != nil {
		t.Fatalf("plannedMigrationSQL(%s): %v", migrationFile, err)
	}

	return &wispIsBlockedDriftDB{
		t:                 t,
		real:              db,
		mock:              mock,
		cursorTable:       ignoredSource.cursorTable,
		migrationBody:     body,
		wantCursorVersion: wantCursorVersion,
	}
}

func (d *wispIsBlockedDriftDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.real.QueryRowContext(ctx, query, args...)
}

func (d *wispIsBlockedDriftDB) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	panic("wispIsBlockedDriftDB: QueryContext not expected on the ignored pre-repair path")
}

func (d *wispIsBlockedDriftDB) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	d.t.Helper()
	switch query {
	case wispIsBlockedColumnDDL:
		d.hasIsBlockedColumn = true
		return execOK{}, nil
	case wispIsBlockedIndexDDL:
		d.hasIsBlockedIndex = true
		return execOK{}, nil
	case d.migrationBody:
		// The pending migration's executed body, byte-for-byte. A wisps
		// table still missing is_blocked fails on its first statement with
		// the same error a real engine gives; once the column exists (the
		// repair ran first) it succeeds -- matching runMigrations' real
		// ordering (preMigrationRepair before execMigrationBody).
		if !d.hasIsBlockedColumn {
			return nil, errors.New("column 'is_blocked' could not be found in any table in scope")
		}
		d.bodyExecuted = true
		return execOK{}, nil
	case "INSERT IGNORE INTO " + d.cursorTable + " (version, content_hash) VALUES (?, ?)":
		if len(args) == 0 {
			d.t.Fatalf("wispIsBlockedDriftDB: cursor INSERT with no version arg")
		}
		gotVersion, ok := args[0].(int)
		if !ok {
			d.t.Fatalf("wispIsBlockedDriftDB: cursor INSERT version arg is %T, want int", args[0])
		}
		if gotVersion != d.wantCursorVersion {
			d.t.Fatalf("wispIsBlockedDriftDB: cursor INSERT recorded version %d, want %d", gotVersion, d.wantCursorVersion)
		}
		d.cursorInserted = true
		return execOK{}, nil
	default:
		d.t.Fatalf("wispIsBlockedDriftDB: unexpected ExecContext query:\n%s", query)
		return nil, nil // unreachable: t.Fatalf stops this goroutine
	}
}

// expectationsWereMet asserts the three INFORMATION_SCHEMA probe expectations
// registered in newWispIsBlockedDriftDB were consumed. Callers check this
// only once runMigrations has already returned nil: an unregistered repair
// (the RED half of the red-green proof below) never issues those probes at
// all, and asserting this unconditionally would report a second, unrelated
// failure alongside the real one.
func (d *wispIsBlockedDriftDB) expectationsWereMet() error {
	return d.mock.ExpectationsWereMet()
}

// execOK is a trivial sql.Result for wispIsBlockedDriftDB's successful exec
// paths above.
type execOK struct{}

func (execOK) LastInsertId() (int64, error) { return 0, nil }
func (execOK) RowsAffected() (int64, error) { return 0, nil }

// TestIgnored15RecomputeHardFailsWithoutIsBlockedRepair is the red-green
// proof for ensureWispIsBlockedForRecompute at the {ignored_schema_migrations,
// 15} registration: it exercises the real runMigrations/preMigrationRepair
// dispatch against the literal embedded ignored/0015 SQL bytes, using
// wispIsBlockedDriftDB to reproduce the exact error a wisps table missing
// is_blocked gets from 0015's frozen UPDATE. With the
// {ignored_schema_migrations, 15} entry in preMigrationRepairs this test
// passes: the column and index are restored before 0015 runs, 0015's own
// embedded body then executes for real, and the version-15 cursor row is
// recorded. With that entry removed it fails with the same "column
// 'is_blocked' could not be found" error a real affected clone hits.
func TestIgnored15RecomputeHardFailsWithoutIsBlockedRepair(t *testing.T) {
	orig := stderr
	stderr = &bytes.Buffer{}
	defer func() { stderr = orig }()

	db := newWispIsBlockedDriftDB(t, "0015_recompute_null_gate_wisp_is_blocked.up.sql", 15)

	// Bounded to exactly version 15: minVersion=14 skips 1..14 (irrelevant to
	// this probe of 0015 alone), upTo=15 stops right after it.
	if _, err := runMigrations(context.Background(), db, ignoredSource, 14, 15, false); err != nil {
		t.Fatalf("runMigrations(ignoredSource, v15) = %v, want nil: a clone whose wisps table lacks is_blocked must have it restored before 0015's frozen recompute runs", err)
	}
	if err := db.expectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
	if !db.hasIsBlockedColumn {
		t.Error("ignored/0015 ran without ever restoring wisps.is_blocked")
	}
	if !db.hasIsBlockedIndex {
		t.Error("ignored/0015 ran without ever restoring idx_wisps_is_blocked")
	}
	if !db.bodyExecuted {
		t.Error("ignored/0015's own embedded recompute body never executed")
	}
	if !db.cursorInserted {
		t.Error("ignored/0015's cursor row (version 15) was never recorded")
	}
}

// TestIgnored7RecomputeHardFailsWithoutIsBlockedRepair is
// TestIgnored15RecomputeHardFailsWithoutIsBlockedRepair's twin for the
// {ignored_schema_migrations, 7} registration: a clone stuck at ignored
// cursor 6 (one that never completed 0006) reaches 0007 -- not 0015 -- first,
// and 0007's frozen recompute is the same shape of unguarded UPDATE against
// wisps.is_blocked ignored/0015 carries. Without the
// {ignored_schema_migrations, 7} entry, such a clone hard-fails on every
// single pass at 0007 and can never advance far enough to reach the
// version-15 entry at all: the unrecoverable case
// ensureWispIsBlockedForRecompute's doc comment describes.
func TestIgnored7RecomputeHardFailsWithoutIsBlockedRepair(t *testing.T) {
	stubUpdatedAtGuard(t)
	orig := stderr
	stderr = &bytes.Buffer{}
	defer func() { stderr = orig }()

	db := newWispIsBlockedDriftDB(t, "0007_recompute_wisp_is_blocked.up.sql", 7)

	// Bounded to exactly version 7: minVersion=6 (the stuck cursor position)
	// skips 1..6, upTo=7 stops right after it.
	if _, err := runMigrations(context.Background(), db, ignoredSource, 6, 7, false); err != nil {
		t.Fatalf("runMigrations(ignoredSource, v7) = %v, want nil: a cursor-6 clone whose wisps table lacks is_blocked must have it restored before 0007's frozen recompute runs", err)
	}
	if err := db.expectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
	if !db.hasIsBlockedColumn {
		t.Error("ignored/0007 ran without ever restoring wisps.is_blocked")
	}
	if !db.hasIsBlockedIndex {
		t.Error("ignored/0007 ran without ever restoring idx_wisps_is_blocked")
	}
	if !db.bodyExecuted {
		t.Error("ignored/0007's own embedded recompute body never executed")
	}
	if !db.cursorInserted {
		t.Error("ignored/0007's cursor row (version 7) was never recorded")
	}
}

func TestEnsureDependenciesIDColumnNoopWhenAlreadyFullyBackfilledAndKeyed(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// Steady state: id exists, nothing left to backfill (WHERE id IS NULL
	// matches no rows), and id is already the primary key. Column presence
	// alone must not short-circuit re-verification (#3/#6 re-entry), but a
	// database that has already fully converged still does no work.
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	mock.ExpectQuery(columnQuery).WithArgs("dependencies", "id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
	mock.ExpectQuery(`(?s)SELECT issue_id, depends_on_issue_id, depends_on_wisp_id, depends_on_external\s+FROM dependencies\s+WHERE id IS NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"issue_id", "depends_on_issue_id", "depends_on_wisp_id", "depends_on_external"}))
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM dependencies WHERE id IS NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	keyColumnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.KEY_COLUMN_USAGE.*TABLE_NAME = \? AND COLUMN_NAME = \? AND CONSTRAINT_NAME = 'PRIMARY'`
	mock.ExpectQuery(keyColumnQuery).WithArgs("dependencies", "id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))

	if err := ensureDependenciesIDColumn(context.Background(), db); err != nil {
		t.Fatalf("ensureDependenciesIDColumn: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestEnsureDependenciesIDColumnBackfillsMissingIDsDeterministically(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// #4690: dependencies already in split-target/content-derived-key shape
	// but never had its surrogate id column added at all (a different
	// historical migration path than this repo's 0043). Add it, backfill
	// with the same deterministic id every insert path and the post-migration
	// rekey pass use, and restore id as the PRIMARY KEY (0043's exact
	// canonical shape -- not just a plain NOT NULL column, see #4690's
	// duplication risk without a key).
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	mock.ExpectQuery(columnQuery).WithArgs("dependencies", "id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE dependencies ADD COLUMN id CHAR\(36\) NULL`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	rows := sqlmock.NewRows([]string{"issue_id", "depends_on_issue_id", "depends_on_wisp_id", "depends_on_external"}).
		AddRow("iss-1", "iss-2", nil, nil).
		AddRow("iss-3", nil, "wisp-1", nil)
	mock.ExpectQuery(`(?s)SELECT issue_id, depends_on_issue_id, depends_on_wisp_id, depends_on_external\s+FROM dependencies\s+WHERE id IS NULL`).
		WillReturnRows(rows)

	id1 := depid.New("iss-1", "iss-2")
	mock.ExpectExec(`(?s)UPDATE dependencies SET id = \?\s+WHERE issue_id = \?.*depends_on_issue_id <=> \?.*depends_on_wisp_id <=> \?.*depends_on_external <=> \?`).
		WithArgs(id1, "iss-1", "iss-2", nil, nil).
		WillReturnResult(sqlmock.NewResult(0, 1))

	id2 := depid.New("iss-3", "wisp-1")
	mock.ExpectExec(`(?s)UPDATE dependencies SET id = \?\s+WHERE issue_id = \?.*depends_on_issue_id <=> \?.*depends_on_wisp_id <=> \?.*depends_on_external <=> \?`).
		WithArgs(id2, "iss-3", nil, "wisp-1", nil).
		WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM dependencies WHERE id IS NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	keyColumnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.KEY_COLUMN_USAGE.*TABLE_NAME = \? AND COLUMN_NAME = \? AND CONSTRAINT_NAME = 'PRIMARY'`
	mock.ExpectQuery(keyColumnQuery).WithArgs("dependencies", "id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE dependencies MODIFY COLUMN id CHAR\(36\) NOT NULL`).
		WillReturnResult(sqlmock.NewResult(0, 0))
	tableConstraintQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLE_CONSTRAINTS.*TABLE_NAME = \? AND CONSTRAINT_TYPE = 'PRIMARY KEY'`
	mock.ExpectQuery(tableConstraintQuery).WithArgs("dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE dependencies ADD PRIMARY KEY \(id\)`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	if err := ensureDependenciesIDColumn(context.Background(), db); err != nil {
		t.Fatalf("ensureDependenciesIDColumn: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestEnsureDependenciesIDColumnDropsExistingPrimaryKeyBeforeAddingID(t *testing.T) {
	// The #4690 drifted shape can leave dependencies keyed some other way
	// (e.g. a composite content-derived key predating the id column). A
	// table carries only one PRIMARY KEY, so the existing one must be
	// dropped before id can become it; the uk_dep_* natural-identity unique
	// keys (0043) enforce the real uniqueness regardless.
	//
	// The foreign keys present come off first and go back last, in the same
	// statement (replaceDependenciesPrimaryKeyWithID): Dolt refuses DROP
	// PRIMARY KEY while a key 0043 re-added with FOREIGN_KEY_CHECKS off is
	// declared, and one statement leaves no state in which a kill has lost a
	// key. A key the table does not declare is neither dropped nor added.
	//
	// The re-add checks every row, so before it the rows each present key
	// refuses are deleted, and each delete that removed rows is logged. A key
	// the table does not declare deletes nothing.
	const (
		dropIssue    = "DROP FOREIGN KEY fk_dep_issue, "
		dropTarget   = "DROP FOREIGN KEY fk_dep_issue_target, "
		swapKey      = "DROP PRIMARY KEY, ADD PRIMARY KEY (id)"
		addIssue     = ", ADD CONSTRAINT fk_dep_issue FOREIGN KEY (issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE"
		addTarget    = ", ADD CONSTRAINT fk_dep_issue_target FOREIGN KEY (depends_on_issue_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE"
		alterPrefix  = "ALTER TABLE dependencies "
		deleteIssue  = "DELETE FROM dependencies WHERE issue_id NOT IN (SELECT id FROM issues)"
		deleteTarget = "DELETE FROM dependencies WHERE depends_on_issue_id IS NOT NULL AND depends_on_issue_id NOT IN (SELECT id FROM issues)"
		noticeIssue  = "schema: migration 0053: deleted 2 dependencies row(s) whose issue_id names an issue that does not exist, which fk_dep_issue refuses (its ON DELETE CASCADE deletes them with the issue)\n"
		noticeTarget = "schema: migration 0053: deleted 1 dependencies row(s) whose depends_on_issue_id names an issue that does not exist, which fk_dep_issue_target refuses (its ON DELETE CASCADE deletes them with the issue)\n"
	)
	type deletion struct {
		sql     string
		deleted int64
	}
	for _, tc := range []struct {
		name                string
		hasIssue, hasTarget bool
		deletes             []deletion
		wantSQL             string
		wantLog             string
	}{
		{
			name: "both foreign keys", hasIssue: true, hasTarget: true,
			deletes: []deletion{{deleteIssue, 2}, {deleteTarget, 1}},
			wantSQL: alterPrefix + dropIssue + dropTarget + swapKey + addIssue + addTarget,
			wantLog: noticeIssue + noticeTarget,
		},
		{
			name: "fk_dep_issue only", hasIssue: true,
			deletes: []deletion{{deleteIssue, 2}},
			wantSQL: alterPrefix + dropIssue + swapKey + addIssue,
			wantLog: noticeIssue,
		},
		{
			name: "fk_dep_issue_target only", hasTarget: true,
			deletes: []deletion{{deleteTarget, 1}},
			wantSQL: alterPrefix + dropTarget + swapKey + addTarget,
			wantLog: noticeTarget,
		},
		{
			name: "both foreign keys and nothing to delete", hasIssue: true, hasTarget: true,
			deletes: []deletion{{deleteIssue, 0}, {deleteTarget, 0}},
			wantSQL: alterPrefix + dropIssue + dropTarget + swapKey + addIssue + addTarget,
		},
		{
			name:    "no foreign keys",
			wantSQL: alterPrefix + swapKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failOnSwallowedAdvisory(t)
			logged := captureLog(t)
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New: %v", err)
			}
			defer db.Close()

			columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
			mock.ExpectQuery(columnQuery).WithArgs("dependencies", "id").
				WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
			mock.ExpectQuery(`(?s)SELECT issue_id, depends_on_issue_id, depends_on_wisp_id, depends_on_external\s+FROM dependencies\s+WHERE id IS NULL`).
				WillReturnRows(sqlmock.NewRows([]string{"issue_id", "depends_on_issue_id", "depends_on_wisp_id", "depends_on_external"}))
			mock.ExpectQuery(`SELECT COUNT\(\*\) FROM dependencies WHERE id IS NULL`).
				WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
			keyColumnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.KEY_COLUMN_USAGE.*TABLE_NAME = \? AND COLUMN_NAME = \? AND CONSTRAINT_NAME = 'PRIMARY'`
			mock.ExpectQuery(keyColumnQuery).WithArgs("dependencies", "id").
				WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
			mock.ExpectExec(`ALTER TABLE dependencies MODIFY COLUMN id CHAR\(36\) NOT NULL`).
				WillReturnResult(sqlmock.NewResult(0, 0))
			tableConstraintQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLE_CONSTRAINTS.*TABLE_NAME = \? AND CONSTRAINT_TYPE = 'PRIMARY KEY'`
			mock.ExpectQuery(tableConstraintQuery).WithArgs("dependencies").
				WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))
			namedConstraintQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLE_CONSTRAINTS.*TABLE_NAME = \? AND CONSTRAINT_NAME = \?`
			for _, fk := range []struct {
				name    string
				present bool
			}{{"fk_dep_issue", tc.hasIssue}, {"fk_dep_issue_target", tc.hasTarget}} {
				count := 0
				if fk.present {
					count = 1
				}
				mock.ExpectQuery(namedConstraintQuery).WithArgs("dependencies", fk.name).
					WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(count))
			}
			for _, d := range tc.deletes {
				mock.ExpectExec("^" + regexp.QuoteMeta(d.sql) + "$").
					WillReturnResult(sqlmock.NewResult(0, d.deleted))
			}
			mock.ExpectExec("^" + regexp.QuoteMeta(tc.wantSQL) + "$").
				WillReturnResult(sqlmock.NewResult(0, 0))

			if err := ensureDependenciesIDColumn(context.Background(), db); err != nil {
				t.Fatalf("ensureDependenciesIDColumn: %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet sql expectations: %v", err)
			}
			if got := logged.String(); got != tc.wantLog {
				t.Fatalf("logged %q, want %q", got, tc.wantLog)
			}
		})
	}
}

func TestEnsureDependenciesIDColumnFailsClearlyOnTargetlessRowInsteadOfBrickingNotNullModify(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// ck_dep_one_target (0041) should make a targetless row unreachable in
	// practice, but if one exists anyway the repair must fail with a clear,
	// actionable error instead of leaving id NULL under a column callers
	// assume is NOT NULL, or letting a blind MODIFY ... NOT NULL abort with a
	// generic, confusing "column cannot be null" error.
	columnQuery := `(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.COLUMNS.*TABLE_NAME = \? AND COLUMN_NAME = \?`
	mock.ExpectQuery(columnQuery).WithArgs("dependencies", "id").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec(`ALTER TABLE dependencies ADD COLUMN id CHAR\(36\) NULL`).
		WillReturnResult(sqlmock.NewResult(0, 0))

	rows := sqlmock.NewRows([]string{"issue_id", "depends_on_issue_id", "depends_on_wisp_id", "depends_on_external"}).
		AddRow("iss-4", nil, nil, nil)
	mock.ExpectQuery(`(?s)SELECT issue_id, depends_on_issue_id, depends_on_wisp_id, depends_on_external\s+FROM dependencies\s+WHERE id IS NULL`).
		WillReturnRows(rows)
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM dependencies WHERE id IS NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))

	err = ensureDependenciesIDColumn(context.Background(), db)
	if err == nil {
		t.Fatal("ensureDependenciesIDColumn = nil error, want a targetless-row error")
	}
	if !strings.Contains(err.Error(), "1 dependencies row") {
		t.Fatalf("ensureDependenciesIDColumn error = %q, want it to name the unbackfillable row count", err)
	}
	// The MODIFY COLUMN ... NOT NULL was never attempted (no mock expectation
	// registered for it above): mock.ExpectationsWereMet catches a stray call.
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestMigration0057GuardsEventValueColumnsIndependently(t *testing.T) {
	sql, err := os.ReadFile("migrations/0057_events_value_columns_idempotent_longtext.up.sql")
	if err != nil {
		t.Fatalf("read 0057 up migration: %v", err)
	}

	// Each column has its own guard variable and its own MODIFY, not one
	// combined check driving both: a single shared check would either skip
	// converting the other column (if only one had already drifted to
	// LONGTEXT) or re-issue a MODIFY on a column that's already LONGTEXT,
	// re-triggering the encoding-flip risk this migration exists to guard
	// against.
	body := string(sql)
	for _, want := range []string{
		"@old_value_needs_fix",
		"@new_value_needs_fix",
		"INFORMATION_SCHEMA.COLUMNS",
		"COLUMN_TYPE = 'text'",
		"ALTER TABLE events MODIFY COLUMN old_value LONGTEXT",
		"ALTER TABLE events MODIFY COLUMN new_value LONGTEXT",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("0057 migration missing independent per-column guard marker %q", want)
		}
	}
	// The two columns must not be MODIFY'd in one combined ALTER statement
	// (that would put them back behind a single guard).
	if strings.Contains(body, "MODIFY COLUMN old_value LONGTEXT, MODIFY COLUMN new_value LONGTEXT") {
		t.Fatal("0057 migration MODIFYs old_value and new_value in one combined ALTER, want independent guards/ALTERs per column")
	}
}

func TestIgnoredMigration0011CleansOrphanedChildCountersShape(t *testing.T) {
	sql, err := os.ReadFile("migrations/ignored/0011_cleanup_orphaned_child_counters.up.sql")
	if err != nil {
		t.Fatalf("read ignored 0011 up migration: %v", err)
	}

	// #4534: counter rows orphaned while fk_counter_parent was dropped brick
	// all inserts once the FK returns; the cleanup must preserve live-wisp
	// counters and delete only rows dangling from issues.
	body := string(sql)
	for _, want := range []string{
		"@has_child_counters",
		"INSERT IGNORE INTO wisp_child_counters",
		"GREATEST(wcc.last_child, cc.last_child)",
		"DELETE cc FROM child_counters cc INNER JOIN wisps w ON w.id = cc.parent_id",
		"DELETE cc FROM child_counters cc LEFT JOIN issues i ON i.id = cc.parent_id WHERE i.id IS NULL",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("ignored 0011 migration missing cleanup marker %q", want)
		}
	}
}

func TestMigration0053NoopsWithoutWispTablesThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "rig-repair-no-wisps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create no-wisps dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	seedSQL := fmt.Sprintf(`
DROP TABLE IF EXISTS wisp_child_counters;
DROP TABLE IF EXISTS wisp_comments;
DROP TABLE IF EXISTS wisp_events;
DROP TABLE IF EXISTS wisp_dependencies;
DROP TABLE IF EXISTS wisp_labels;
DROP TABLE IF EXISTS wisps;
DELETE FROM schema_migrations WHERE version = %d;
`, LatestVersion())
	migrationSQL, err := fs.ReadFile(mainSource.files, "migrations/0053_repair_rig_wisps.up.sql")
	if err != nil {
		t.Fatalf("read 0053 migration: %v", err)
	}
	runDoltSQL(t, dir, seedSQL+"\n"+string(migrationSQL))

	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps'`, "0")
}

// TestMigration0056NoopsWithoutWispCommentsThroughDoltCLI pins the fresh-clone
// guard for the comments-keyset index: main migrations run before the ignored
// chain materializes the clone-local wisp_% tables, so migration 0056 must
// no-op its wisp half when wisp_comments is absent. A bare
// CREATE INDEX ... ON wisp_comments would fail at PREPARE ("table not found")
// and brick the first writable open. The durable comments half still runs.
// The seed below drops wisp_comments before re-applying 0056 in isolation:
// the bundle itself does create the table (main-plane 0021), so the absent
// case has to be staged rather than assumed.
func TestMigration0056NoopsWithoutWispCommentsThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "comments-keyset-no-wisps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create no-wisps dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	seedSQL := fmt.Sprintf(`
DROP TABLE IF EXISTS wisp_comments;
DELETE FROM schema_migrations WHERE version = %d;
`, LatestVersion())
	migrationSQL, err := fs.ReadFile(mainSource.files, "migrations/0056_add_comments_keyset_index.up.sql")
	if err != nil {
		t.Fatalf("read 0056 migration: %v", err)
	}
	runDoltSQL(t, dir, seedSQL+"\n"+string(migrationSQL))

	// Wisp half no-oped: no wisp_comments table was created, no error raised.
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisp_comments'`, "0")
	// Comments half ran: the durable composite index is present (one distinct
	// index name; a composite spans three STATISTICS rows).
	requireDoltCount(t, dir,
		`SELECT COUNT(DISTINCT INDEX_NAME) AS c FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'comments' AND INDEX_NAME = 'idx_comments_issue_created_id'`, "1")
}

// TestMigration0065NoopsWithoutWispCommentsThroughDoltCLI is what licenses
// cliSubstituteAssumesWispTables: the fresh-bundle substitute for 0065 is a
// bare MODIFY that aborts the batch with "table not found" on a database that
// never synced wisp_comments (#4695/#4176), so replay callers use the frozen
// source text instead -- and this pins that the frozen text really does
// tolerate the absent table rather than merely being assumed to. A missing
// table makes the INFORMATION_SCHEMA probe yield NULL, and IF(NULL = 1, ...)
// takes the 'SELECT 1' branch.
func TestMigration0065NoopsWithoutWispCommentsThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "widen-wisp-comments-no-wisps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create no-wisps dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	seedSQL := fmt.Sprintf(`
DROP TABLE IF EXISTS wisp_comments;
DELETE FROM schema_migrations WHERE version = %d;
`, LatestVersion())
	migrationSQL, err := fs.ReadFile(mainSource.files, "migrations/0065_widen_wisp_comments_text.up.sql")
	if err != nil {
		t.Fatalf("read 0065 migration: %v", err)
	}
	runDoltSQL(t, dir, seedSQL+"\n"+string(migrationSQL))

	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisp_comments'`, "0")

	// Control: the same absent table under the registered substitute is the
	// failure this test exists to route around. Without it, "the frozen text
	// tolerates it" would be indistinguishable from "nothing here can fail".
	substitute := cliCompatibleMigrationSQL("0065_widen_wisp_comments_text.up.sql", string(migrationSQL))
	if substitute == string(migrationSQL) {
		t.Fatal("0065 has no registered CLI substitute; this test's control is vacuous")
	}
	if err := runDoltSQLExpectingError(t, dir, substitute); err == nil {
		t.Fatal("0065 CLI substitute unexpectedly succeeded against an absent wisp_comments")
	}
}

func TestMigration0053RepairsRigWispsThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "rig-repair")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create rig repair dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	const rigID = "schema-cli-rig"
	const targetID = "schema-cli-target"
	const sourceID = "schema-cli-source"
	seedSQL := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS wisp_child_counters (
    parent_id VARCHAR(255) PRIMARY KEY,
    last_child INT NOT NULL DEFAULT 0
);
DELETE FROM schema_migrations WHERE version = %d;
INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type)
VALUES (%s, 'target', '', '', '', '', 'open', 2, 'task'),
       (%s, 'source', '', '', '', '', 'open', 2, 'task');
INSERT INTO wisps (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type, ephemeral)
VALUES (%s, 'Rig identity', '', '', '', '', 'open', 1, 'rig', 1);
INSERT INTO wisp_labels (issue_id, label) VALUES (%s, 'gt:rig');
INSERT INTO wisp_dependencies (id, issue_id, depends_on_issue_id, type, created_at, created_by, metadata)
VALUES (%s, %s, %s, 'blocks', NOW(), 'tester', JSON_OBJECT());
INSERT INTO dependencies (id, issue_id, depends_on_wisp_id, type, created_at, created_by, metadata)
VALUES (%s, %s, %s, 'blocks', NOW(), 'tester', JSON_OBJECT());
INSERT INTO wisp_events (id, issue_id, event_type, actor, created_at)
VALUES ('11111111-1111-1111-1111-111111111111', %s, 'created', 'tester', NOW());
INSERT INTO wisp_comments (id, issue_id, author, text, created_at)
VALUES ('22222222-2222-2222-2222-222222222222', %s, 'tester', 'durable identity', NOW());
INSERT INTO wisp_child_counters (parent_id, last_child) VALUES (%s, 7);
`, LatestVersion(),
		doltSQLString(targetID), doltSQLString(sourceID), doltSQLString(rigID),
		doltSQLString(rigID), doltSQLString(depid.New(rigID, targetID)),
		doltSQLString(rigID), doltSQLString(targetID), doltSQLString(depid.New(sourceID, rigID)),
		doltSQLString(sourceID), doltSQLString(rigID), doltSQLString(rigID),
		doltSQLString(rigID), doltSQLString(rigID))
	migrationSQL, err := fs.ReadFile(mainSource.files, "migrations/0053_repair_rig_wisps.up.sql")
	if err != nil {
		t.Fatalf("read 0053 migration: %v", err)
	}
	runDoltSQL(t, dir, seedSQL+"\n"+cliCompatibleMigrationSQL("0053_repair_rig_wisps.up.sql", string(migrationSQL)))

	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM issues WHERE id = 'schema-cli-rig' AND issue_type = 'rig' AND ephemeral = 0`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM wisps WHERE id = 'schema-cli-rig'`, "0")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM labels WHERE issue_id = 'schema-cli-rig' AND label = 'gt:rig'`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM dependencies WHERE issue_id = 'schema-cli-rig' AND depends_on_issue_id = 'schema-cli-target'`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM dependencies WHERE issue_id = 'schema-cli-source' AND depends_on_issue_id = 'schema-cli-rig' AND depends_on_wisp_id IS NULL`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM comments WHERE issue_id = 'schema-cli-rig'`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM child_counters WHERE parent_id = 'schema-cli-rig' AND last_child = 7`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM wisp_child_counters WHERE parent_id = 'schema-cli-rig'`, "0")
}

func TestMigration0047RepairsMissingWispTablesThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "mixed-blocked-repair-no-wisps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create no-wisps dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	// Reproduce #4695/#4176: a clone whose main cursor arrives at 0047 with
	// the (dolt_ignore'd, never-synced) wisp tables entirely absent. Seed a
	// normal issue-to-issue block edge so the recompute has real work to do.
	const blockerID = "schema-cli-0047-blocker"
	const blockedID = "schema-cli-0047-blocked"
	seedSQL := fmt.Sprintf(`
DROP TABLE IF EXISTS wisp_child_counters;
DROP TABLE IF EXISTS wisp_comments;
DROP TABLE IF EXISTS wisp_events;
DROP TABLE IF EXISTS wisp_dependencies;
DROP TABLE IF EXISTS wisp_labels;
DROP TABLE IF EXISTS wisps;
DELETE FROM schema_migrations WHERE version = 47;
INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type)
VALUES (%s, 'blocker', '', '', '', '', 'open', 2, 'task'),
       (%s, 'blocked', '', '', '', '', 'open', 2, 'task');
INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_at, created_by, metadata)
VALUES (%s, %s, %s, 'blocks', NOW(), 'tester', JSON_OBJECT());
`,
		doltSQLString(blockerID), doltSQLString(blockedID),
		doltSQLString(depid.New(blockedID, blockerID)), doltSQLString(blockedID), doltSQLString(blockerID))

	migrationSQL, err := fs.ReadFile(mainSource.files, "migrations/0047_recompute_mixed_is_blocked.up.sql")
	if err != nil {
		t.Fatalf("read 0047 migration: %v", err)
	}
	// The repair DDL that ensureWispTablesForMixedBlockedRecompute issues in
	// Go (plain CREATE TABLE IF NOT EXISTS, no PREPARE) precedes the frozen
	// migration text, exactly mirroring preMigrationRepair's ordering.
	repairSQL := wispsTableDDLForMigration0047 + "\n" + wispDependenciesTableDDLForMigration0047 + "\n"
	runDoltSQL(t, dir, seedSQL+"\n"+repairSQL+string(migrationSQL))

	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps'`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisp_dependencies'`, "1")
	requireDoltCount(t, dir,
		fmt.Sprintf(`SELECT COUNT(*) AS c FROM issues WHERE id = %s AND is_blocked = 1`, doltSQLString(blockedID)), "1")
	requireDoltCount(t, dir,
		fmt.Sprintf(`SELECT COUNT(*) AS c FROM issues WHERE id = %s AND is_blocked = 0`, doltSQLString(blockerID)), "1")
}

// dependenciesIDRepairSQLForTest mirrors ensureDependenciesIDColumn's Go
// logic (migration_repairs.go) for a single known row, since plain SQL
// cannot reproduce depid.New's UUIDv5 derivation -- CLI tests seed exactly
// one dependency edge and precompute its id in Go. Unlike the real Go
// function, the "is this step already done" checks run here in Go (via a
// live query against dir) rather than as SET/IF/PREPARE dynamic SQL: the
// Dolt CLI does not reliably apply some prepared ALTER TABLE statements
// (see cli_migrations.go's cliCompatibleMigrationSQL doc and its
// per-migration direct-DDL substitutes for exactly this reason), so a
// PREPARE'd ADD COLUMN here is invisible to the very next statement in the
// same dolt sql -f batch. Deciding state in Go and emitting only direct
// (unprepared) DDL sidesteps that CLI limitation while still being safe to
// call more than once against the same database.
func dependenciesIDRepairSQLForTest(t *testing.T, dir, issueID, targetIssueID, precomputedID string) string {
	t.Helper()
	hasID := queryDoltCSV(t, dir, `
		SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND COLUMN_NAME = 'id'`)[0]["c"] != "0"
	idIsPK := hasID && queryDoltCSV(t, dir, `
		SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND COLUMN_NAME = 'id' AND CONSTRAINT_NAME = 'PRIMARY'`)[0]["c"] != "0"

	var b strings.Builder
	if !hasID {
		b.WriteString("ALTER TABLE dependencies ADD COLUMN id CHAR(36) NULL;\n")
		fmt.Fprintf(&b, `UPDATE dependencies SET id = %s
WHERE issue_id = %s
  AND depends_on_issue_id <=> %s
  AND depends_on_wisp_id <=> NULL
  AND depends_on_external <=> NULL
  AND id IS NULL;
`, doltSQLString(precomputedID), doltSQLString(issueID), doltSQLString(targetIssueID))
	}
	if !idIsPK {
		b.WriteString("ALTER TABLE dependencies MODIFY COLUMN id CHAR(36) NOT NULL;\n")
		hasAnyPK := queryDoltCSV(t, dir, `
			SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS
			WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND CONSTRAINT_TYPE = 'PRIMARY KEY'`)[0]["c"] != "0"
		if hasAnyPK {
			// replaceDependenciesPrimaryKeyWithID's statements, for the
			// foreign keys the table declares: delete the rows each refuses,
			// then swap the key around them.
			var present []dependenciesForeignKey
			for _, fk := range dependenciesForeignKeys {
				if queryDoltCSV(t, dir, fmt.Sprintf(`
					SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS
					WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND CONSTRAINT_NAME = %s`,
					doltSQLString(fk.name)))[0]["c"] != "0" {
					present = append(present, fk)
				}
			}
			for _, fk := range present {
				b.WriteString(fk.rejected + ";\n")
			}
			b.WriteString(dependenciesRekeySQL(present) + ";\n")
		} else {
			b.WriteString("ALTER TABLE dependencies ADD PRIMARY KEY (id);\n")
		}
	}
	return b.String()
}

func TestMigration0053NoopsWhenDependenciesMissingIDColumnThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "rig-repair-no-dep-id")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create no-dep-id dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	// Reproduce #4690: dependencies already in split-target/content-derived
	// key shape (the uk_dep_* unique keys on issue_id + typed target, added
	// by 0043, already give it a natural identity), but its surrogate id
	// column was never added at all by this clone's history (a different
	// migration path than this repo's 0043, which both drops the older
	// generated depends_on_id column AND adds id in the same step). Seed one
	// ordinary (non-rig) edge -- zero rig wisps exist, matching the
	// reporter's confirmed-safe-to-no-op precondition -- and drop id,
	// leaving the table keyless (Dolt supports this; the uk_dep_* unique
	// keys still enforce the real identity).
	const sourceID = "schema-cli-0053-source"
	const targetID = "schema-cli-0053-target"
	seedSQL := fmt.Sprintf(`
INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type)
VALUES (%s, 'source', '', '', '', '', 'open', 2, 'task'),
       (%s, 'target', '', '', '', '', 'open', 2, 'task');
INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_at, created_by, metadata)
VALUES (%s, %s, %s, 'blocks', NOW(), 'tester', JSON_OBJECT());
ALTER TABLE dependencies DROP PRIMARY KEY;
ALTER TABLE dependencies DROP COLUMN id;
DELETE FROM schema_migrations WHERE version = 53;
`,
		doltSQLString(sourceID), doltSQLString(targetID),
		doltSQLString(depid.New(sourceID, targetID)), doltSQLString(sourceID), doltSQLString(targetID))
	runDoltSQL(t, dir, seedSQL)

	// dependenciesIDRepairSQLForTest mirrors ensureDependenciesIDColumn's Go
	// logic (add the column, backfill, then restore it as the PRIMARY KEY --
	// #2's fix, not just a plain NOT NULL column) for this one known edge.
	repairID := depid.New(sourceID, targetID)
	runDoltSQL(t, dir, dependenciesIDRepairSQLForTest(t, dir, sourceID, targetID, repairID))

	migrationSQL, err := fs.ReadFile(mainSource.files, "migrations/0053_repair_rig_wisps.up.sql")
	if err != nil {
		t.Fatalf("read 0053 migration: %v", err)
	}
	runDoltSQL(t, dir, string(migrationSQL))

	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND COLUMN_NAME = 'id'`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND COLUMN_NAME = 'id' AND CONSTRAINT_NAME = 'PRIMARY'`, "1")
	requireDoltCount(t, dir,
		fmt.Sprintf(`SELECT COUNT(*) AS c FROM dependencies WHERE issue_id = %s AND id = %s`, doltSQLString(sourceID), doltSQLString(repairID)), "1")
}

func TestMigration0057IsIdempotentOnAlreadyLongtextEventsThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "events-longtext-idempotent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create events-longtext-idempotent dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	migrationSQL, err := fs.ReadFile(mainSource.files, "migrations/0057_events_value_columns_idempotent_longtext.up.sql")
	if err != nil {
		t.Fatalf("read 0057 migration: %v", err)
	}

	// events.old_value/new_value are already LONGTEXT after the fresh chain
	// (0048's unconditional MODIFY). Re-running 0057's guarded SQL a second
	// time -- simulating any repeat pass through this version -- must take
	// the no-op branch for BOTH columns independently rather than re-issuing
	// MODIFY on either one, which is exactly the drift 0048 itself lacks a
	// guard against (#4353). This does not, and cannot, reproduce a raw
	// re-execution of 0048's own frozen SQL by tooling outside bd's
	// cursor-gated migrate chain; see 0057's header comment for that
	// boundary.
	runDoltSQL(t, dir, string(migrationSQL))
	runDoltSQL(t, dir, string(migrationSQL))

	requireDoltColumnShape(t, dir, "events", "old_value", "longtext", "YES")
	requireDoltColumnShape(t, dir, "events", "new_value", "longtext", "YES")
}

// wispIsBlockedColumnSQLForTest decides, from live DB state, whether
// wisps.is_blocked (added by ignored/0006_add_wisp_is_blocked.up.sql) and its
// index still need adding, and emits direct DDL if so. Same rationale as
// dependenciesIDRepairSQLForTest: 0006's own ADD COLUMN/CREATE INDEX are
// PREPARE'd, and the Dolt CLI does not reliably apply a prepared ALTER TABLE
// in this path, so a fresh wisps table (created by this test's v47 repair
// injection, not through the ignored sequence) never actually gains the
// column before ignored/0007 needs it.
func wispIsBlockedColumnSQLForTest(t *testing.T, dir string) string {
	t.Helper()
	hasColumn := queryDoltCSV(t, dir, `
		SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND COLUMN_NAME = 'is_blocked'`)[0]["c"] != "0"
	hasIndex := queryDoltCSV(t, dir, `
		SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND INDEX_NAME = 'idx_wisps_is_blocked'`)[0]["c"] != "0"

	var b strings.Builder
	if !hasColumn {
		b.WriteString("ALTER TABLE wisps ADD COLUMN is_blocked TINYINT(1) NOT NULL DEFAULT 0;\n")
	}
	if !hasIndex {
		b.WriteString("CREATE INDEX idx_wisps_is_blocked ON wisps(is_blocked, status);\n")
	}
	return b.String()
}

// wispArrivalSeqSQLForTest is ignored/0029's effect as direct DDL, decided in
// Go from live state: the column and its unique index, each only if absent.
// Same Dolt-CLI prepared-ALTER limitation as wispIsBlockedColumnSQLForTest:
// 0029's guarded ADD COLUMN is PREPARE'd and the CLI no-ops it, so the
// PREPARE'd CREATE UNIQUE INDEX right after it fails on a column that is not
// there ("key column 'arrival_seq' doesn't exist in table").
func wispArrivalSeqSQLForTest(t *testing.T, dir string) string {
	t.Helper()
	hasColumn := queryDoltCSV(t, dir, `
		SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND COLUMN_NAME = 'arrival_seq'`)[0]["c"] != "0"
	hasIndex := queryDoltCSV(t, dir, `
		SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND INDEX_NAME = 'uk_wisps_arrival_seq'`)[0]["c"] != "0"

	var b strings.Builder
	if !hasColumn {
		b.WriteString("ALTER TABLE wisps ADD COLUMN arrival_seq BIGINT;\n")
	}
	if !hasIndex {
		b.WriteString("CREATE UNIQUE INDEX uk_wisps_arrival_seq ON wisps (arrival_seq);\n")
	}
	return b.String()
}

// TestFullChainFromPreWispsAndMissingDependenciesIDConvergesThroughDoltCLI is
// the acceptance test for the migration-chain-hardening branch: it seeds a
// database simultaneously in BOTH drifted shapes this branch fixes --
// #4695/#4176 (cursor arrives with the wisp tables absent) and #4690
// (dependencies never got its surrogate id column) -- and drives the
// migration chain all the way through the main sequence AND the ignored
// sequence to the latest version, the 0047 -> 0053 -> 0056 -> 0057 -> ignored path
// the narrower per-fix CLI tests above stop short of.
//
// Like every other CLI test in this file, this applies migration SQL text
// directly (via cliCompatibleMigrationSQL, the same substitution
// AllMigrationsSQL() uses) rather than calling schema.MigrateUp: the Dolt
// CLI test path here proves the frozen migration files plus the repair SQL
// converge to the correct end state, not the Go orchestration around them
// (runMigrations' commit atomicity is covered separately, and by a real cgo
// embedded-dolt test: see
// internal/storage/embeddeddolt's TestEmbeddedMigrateRepairedDependenciesIDColumnCommitsAtomicallyWithVersion53_4690).
func TestFullChainFromPreWispsAndMissingDependenciesIDConvergesThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "full-chain-convergence")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")

	// Build the schema genuinely bounded at v46 -- the real shape those
	// migrations produce, not a hand-simplified stand-in -- using the same
	// cliCompatibleMigrationSQL substitution AllMigrationsSQL() itself uses.
	const seedCursor = 46
	recordCursorSQL := func(cursorTable, name string, version int, data []byte) string {
		sum := sha256.Sum256(data)
		return fmt.Sprintf("INSERT IGNORE INTO %s (version, content_hash) VALUES (%d, %s);\n",
			cursorTable, version, doltSQLString(hex.EncodeToString(sum[:])))
	}
	var bounded strings.Builder
	bounded.WriteString(mainSource.bootstrapSQL())
	bounded.WriteString(";\n")
	for _, f := range mainSource.list() {
		if f.version > seedCursor {
			continue
		}
		data, err := fs.ReadFile(mainSource.files, mainSource.dir+"/"+f.name)
		if err != nil {
			t.Fatalf("read %s: %v", f.name, err)
		}
		bounded.WriteString(cliCompatibleMigrationSQL(f.name, string(data)))
		bounded.WriteString("\n")
		bounded.WriteString(recordCursorSQL("schema_migrations", f.name, f.version, data))
	}
	runDoltSQL(t, dir, bounded.String())

	// Reproduce #4695/#4176 AND #4690 simultaneously: the wisp tables never
	// synced (dolt_ignore'd, absent even though the cursor is past the
	// migrations that create them), and dependencies lost its surrogate id
	// column (a different historical migration path than 0043).
	const blockerID = "full-chain-blocker"
	const blockedID = "full-chain-blocked"
	depID := depid.New(blockedID, blockerID)
	seedSQL := fmt.Sprintf(`
DROP TABLE IF EXISTS wisp_child_counters;
DROP TABLE IF EXISTS wisp_comments;
DROP TABLE IF EXISTS wisp_events;
DROP TABLE IF EXISTS wisp_dependencies;
DROP TABLE IF EXISTS wisp_labels;
DROP TABLE IF EXISTS wisps;
INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, priority, issue_type)
VALUES (%s, 'blocker', '', '', '', '', 'open', 2, 'task'),
       (%s, 'blocked', '', '', '', '', 'open', 2, 'task');
INSERT INTO dependencies (id, issue_id, depends_on_issue_id, type, created_at, created_by, metadata)
VALUES (%s, %s, %s, 'blocks', NOW(), 'tester', JSON_OBJECT());
ALTER TABLE dependencies DROP PRIMARY KEY;
ALTER TABLE dependencies DROP COLUMN id;
`,
		doltSQLString(blockerID), doltSQLString(blockedID),
		doltSQLString(depID), doltSQLString(blockedID), doltSQLString(blockerID))
	runDoltSQL(t, dir, seedSQL)

	// Drive the main sequence 47..latest (injecting each affected version's
	// repair immediately before its own frozen SQL, mirroring
	// preMigrationRepair's dispatch), then the ignored sequence 1..latest.
	applyRemainingChain := func() {
		var b strings.Builder
		flush := func() {
			if b.Len() == 0 {
				return
			}
			runDoltSQL(t, dir, b.String())
			b.Reset()
		}
		for _, f := range mainSource.list() {
			if f.version <= seedCursor {
				continue
			}
			switch f.version {
			case 47:
				b.WriteString(wispsTableDDLForMigration0047)
				b.WriteString("\n")
				b.WriteString(wispDependenciesTableDDLForMigration0047)
				b.WriteString("\n")
			case 53:
				// dependenciesIDRepairSQLForTest queries live DB state, so
				// the batch built so far must actually be applied first --
				// it decides "hasID"/"idIsPK" from what's really in dir, not
				// from statements still sitting unexecuted in b.
				flush()
				b.WriteString(dependenciesIDRepairSQLForTest(t, dir, blockedID, blockerID, depID))
				b.WriteString("\n")
			}
			data, err := fs.ReadFile(mainSource.files, mainSource.dir+"/"+f.name)
			if err != nil {
				t.Fatalf("read %s: %v", f.name, err)
			}
			if cliSubstituteAssumesWispTables(f.name) {
				// These substitutes assume every wisp_* table already exists
				// -- true for a fresh AllMigrationsSQL() bundle, where the
				// ignored sequence's final committed shape is all that
				// matters, but not here: this test's ordering deliberately
				// matches real MigrateUp (main before ignored), so at this
				// point only wisps and wisp_dependencies exist yet. The raw
				// frozen text's own guards handle that correctly (0053's
				// @has_wisps/@has_wisp_labels/... proven by
				// TestMigration0053NoopsWithoutWispTablesThroughDoltCLI;
				// 0065's by TestMigration0065NoopsWithoutWispCommentsThroughDoltCLI),
				// so use it unsubstituted here.
				b.WriteString(string(data))
			} else {
				b.WriteString(cliCompatibleMigrationSQL(f.name, string(data)))
			}
			b.WriteString("\n")
			b.WriteString(recordCursorSQL("schema_migrations", f.name, f.version, data))
		}
		b.WriteString(ignoredSource.bootstrapSQL())
		b.WriteString(";\n")
		for _, f := range ignoredSource.list() {
			if f.name == "0006_add_wisp_is_blocked.up.sql" {
				// Same Dolt-CLI prepared-ALTER limitation as the v53 repair
				// above: 0006's ADD COLUMN/CREATE INDEX are PREPARE'd, and a
				// prepared ALTER TABLE is not reliably applied through this
				// path (cli_migrations.go), so 0007 (which needs
				// wisps.is_blocked to already exist) fails right after it.
				// Decide state in Go and emit direct DDL instead, same
				// technique as dependenciesIDRepairSQLForTest.
				flush()
				b.WriteString(wispIsBlockedColumnSQLForTest(t, dir))
				b.WriteString("\n")
			}
			if f.name == "0029_add_wisps_arrival_seq.up.sql" {
				// The same limitation once more: 0029's PREPARE'd ADD COLUMN
				// no-ops through the CLI, and its PREPARE'd unique index then
				// names a column that does not exist. Apply its effect as direct
				// DDL; the frozen text after it finds both and no-ops.
				flush()
				b.WriteString(wispArrivalSeqSQLForTest(t, dir))
				b.WriteString("\n")
			}
			data, err := fs.ReadFile(ignoredSource.files, ignoredSource.dir+"/"+f.name)
			if err != nil {
				t.Fatalf("read ignored %s: %v", f.name, err)
			}
			b.WriteString(cliCompatibleMigrationSQL(f.name, string(data)))
			b.WriteString("\n")
			b.WriteString(recordCursorSQL("ignored_schema_migrations", f.name, f.version, data))
		}
		flush()
	}

	applyRemainingChain()

	assertConverged := func() {
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps'`, "1")
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisp_dependencies'`, "1")
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND COLUMN_NAME = 'no_history'`, "1")
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND COLUMN_NAME = 'started_at'`, "1")
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisp_dependencies' AND INDEX_NAME = 'idx_wisp_dep_type'`, "1")
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND INDEX_NAME = 'uk_wisps_arrival_seq' AND COLUMN_NAME = 'arrival_seq' AND NON_UNIQUE = 0`, "1")

		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND COLUMN_NAME = 'id'`, "1")
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'dependencies' AND COLUMN_NAME = 'id' AND CONSTRAINT_NAME = 'PRIMARY'`, "1")
		requireDoltCount(t, dir,
			`SELECT COUNT(*) AS c FROM dependencies WHERE id IS NULL`, "0")
		requireDoltCount(t, dir,
			fmt.Sprintf(`SELECT COUNT(*) AS c FROM dependencies WHERE issue_id = %s AND id = %s`, doltSQLString(blockedID), doltSQLString(depID)), "1")
		requireDoltCount(t, dir, `SELECT COUNT(*) AS c FROM dependencies`, "1")

		requireDoltCount(t, dir,
			fmt.Sprintf(`SELECT COUNT(*) AS c FROM issues WHERE id = %s AND is_blocked = 1`, doltSQLString(blockedID)), "1")
		requireDoltCount(t, dir,
			fmt.Sprintf(`SELECT COUNT(*) AS c FROM issues WHERE id = %s AND is_blocked = 0`, doltSQLString(blockerID)), "1")

		requireDoltCount(t, dir,
			fmt.Sprintf(`SELECT COUNT(*) AS c FROM schema_migrations WHERE version = %d`, LatestVersion()), "1")
		requireDoltCount(t, dir,
			fmt.Sprintf(`SELECT COUNT(*) AS c FROM ignored_schema_migrations WHERE version = %d`, LatestIgnoredVersion()), "1")
	}
	assertConverged()

	// Re-open: a real second schema.MigrateUp on this database would see
	// both cursors already at latest and do nothing at all -- this harness
	// applies raw migration SQL text directly (see the package doc comment
	// above) rather than calling MigrateUp, so it has no cursor gate to
	// reproduce that no-op with. Re-running every migration file
	// unconditionally is NOT an equivalent stand-in: some of the
	// cliCompatibleMigrationSQL substitutes this test also relies on (0054's
	// and 0055's direct-DDL lease-column bundles, in particular) are
	// deliberately single-application fresh-bundle DDL, not idempotent, and
	// re-running them is a false failure orthogonal to this branch's fixes.
	//
	// What a re-open must prove for THIS branch is narrower and more
	// precise: (1) both repair-detection helpers, queried fresh against live
	// state, find nothing left to do -- proving ensureDependenciesIDColumn's
	// and the wisp-tables repair's target state is fully converged, not just
	// "ran once and happened to look right"; and (2) the three frozen
	// migration files this branch's fixes actually touch (0047, 0053, 0057)
	// are safe to re-run on the now-converged database without error or
	// drift, which their own guards (not this test) are responsible for.
	if repair := dependenciesIDRepairSQLForTest(t, dir, blockedID, blockerID, depID); repair != "" {
		t.Fatalf("dependencies id repair has more work after convergence, want none:\n%s", repair)
	}
	if repair := wispIsBlockedColumnSQLForTest(t, dir); repair != "" {
		t.Fatalf("wisps.is_blocked repair has more work after convergence, want none:\n%s", repair)
	}
	if repair := wispArrivalSeqSQLForTest(t, dir); repair != "" {
		t.Fatalf("wisps.arrival_seq repair has more work after convergence, want none:\n%s", repair)
	}
	for _, name := range []string{
		"0047_recompute_mixed_is_blocked.up.sql",
		"0053_repair_rig_wisps.up.sql",
		"0057_events_value_columns_idempotent_longtext.up.sql",
	} {
		data, err := fs.ReadFile(mainSource.files, mainSource.dir+"/"+name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		runDoltSQL(t, dir, string(data))
	}
	assertConverged()
}

func TestWispDependenciesSplitTargetBackfillPrefersWispOverIssueThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "wisp-dependency-split")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create wisp dependency split dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")

	var repairSQL strings.Builder
	for _, col := range wispDependenciesSplitTargetColumns() {
		fmt.Fprintf(&repairSQL, "ALTER TABLE wisp_dependencies ADD COLUMN %s %s;\n", col.name, col.definition)
	}
	for _, stmt := range wispDependenciesSplitTargetBackfillSQL() {
		repairSQL.WriteString(stmt)
		repairSQL.WriteString(";\n")
	}

	const sourceID = "source-wisp"
	const ambiguousID = "ambiguous-target"
	seedSQL := fmt.Sprintf(`
CREATE TABLE issues (
    id VARCHAR(255) PRIMARY KEY
);
CREATE TABLE wisps (
    id VARCHAR(255) PRIMARY KEY
);
CREATE TABLE wisp_dependencies (
    issue_id VARCHAR(255) NOT NULL,
    depends_on_id VARCHAR(255) NOT NULL,
    PRIMARY KEY (issue_id, depends_on_id)
);
INSERT INTO issues (id) VALUES (%s);
INSERT INTO wisps (id) VALUES (%s), (%s);
INSERT INTO wisp_dependencies (issue_id, depends_on_id) VALUES (%s, %s);
`, doltSQLString(ambiguousID),
		doltSQLString(sourceID), doltSQLString(ambiguousID),
		doltSQLString(sourceID), doltSQLString(ambiguousID))
	runDoltSQL(t, dir, seedSQL+repairSQL.String())

	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM wisp_dependencies WHERE issue_id = 'source-wisp' AND depends_on_wisp_id = 'ambiguous-target' AND depends_on_issue_id IS NULL AND depends_on_external IS NULL`, "1")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM wisp_dependencies WHERE issue_id = 'source-wisp' AND depends_on_issue_id = 'ambiguous-target'`, "0")
}

// TestWispDependenciesSplitTargetBackfillLeavesTargetsUpdatedAtThroughDoltCLI
// pins that the split-target pre-repair (run before 0047 and 0053) classifies
// a wisp dependency's target without stamping it: go-mysql-server applies
// the ON UPDATE CURRENT_TIMESTAMP of every table a multi-table UPDATE joins,
// so the JOIN form this backfill used before stamped every issue and wisp a
// wisp dependency points at (gastownhall/beads#5981).
func TestWispDependenciesSplitTargetBackfillLeavesTargetsUpdatedAtThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "wisp-dependency-split-stamps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create wisp dependency split dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")

	var repairSQL strings.Builder
	for _, col := range wispDependenciesSplitTargetColumns() {
		fmt.Fprintf(&repairSQL, "ALTER TABLE wisp_dependencies ADD COLUMN %s %s;\n", col.name, col.definition)
	}
	for _, stmt := range wispDependenciesSplitTargetBackfillSQL() {
		repairSQL.WriteString(stmt)
		repairSQL.WriteString(";\n")
	}

	const seedSQL = `
CREATE TABLE issues (
    id VARCHAR(255) PRIMARY KEY,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
);
CREATE TABLE wisps (
    id VARCHAR(255) PRIMARY KEY,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
);
CREATE TABLE wisp_dependencies (
    issue_id VARCHAR(255) NOT NULL,
    depends_on_id VARCHAR(255) NOT NULL,
    PRIMARY KEY (issue_id, depends_on_id)
);
INSERT INTO issues (id, updated_at) VALUES ('issue-target', '2025-01-02 03:04:05');
INSERT INTO wisps (id, updated_at) VALUES ('source-wisp', '2025-01-02 03:04:05'), ('wisp-target', '2025-01-02 03:04:05');
INSERT INTO wisp_dependencies (issue_id, depends_on_id) VALUES ('source-wisp', 'issue-target'), ('source-wisp', 'wisp-target'), ('source-wisp', 'external:gh-1');
`
	runDoltSQL(t, dir, seedSQL+repairSQL.String())

	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM wisp_dependencies WHERE (depends_on_id = 'issue-target' AND depends_on_issue_id = 'issue-target') OR (depends_on_id = 'wisp-target' AND depends_on_wisp_id = 'wisp-target') OR (depends_on_id = 'external:gh-1' AND depends_on_external = 'external:gh-1')`, "3")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM issues WHERE updated_at <> '2025-01-02 03:04:05'`, "0")
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM wisps WHERE updated_at <> '2025-01-02 03:04:05'`, "0")
}

func TestMigration0047HandlesLegacyWispDependenciesShape(t *testing.T) {
	sql, err := os.ReadFile("migrations/0047_recompute_mixed_is_blocked.up.sql")
	if err != nil {
		t.Fatalf("read 0047 up migration: %v", err)
	}

	body := string(sql)
	for _, want := range []string{
		"@wisp_dependencies_needs_split",
		"ALTER TABLE wisp_dependencies ADD COLUMN depends_on_issue_id",
		"ALTER TABLE wisp_dependencies ADD COLUMN depends_on_wisp_id",
		"ALTER TABLE wisp_dependencies ADD COLUMN depends_on_id VARCHAR(255) AS",
		"cd.depends_on_issue_id",
		"d.depends_on_wisp_id",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("0047 migration missing legacy wisp_dependencies compatibility marker %q", want)
		}
	}
}

func TestCLICompatibleMigration0046UsesFreshSchemaDDLOnly(t *testing.T) {
	got := cliCompatibleMigrationSQL("0046_add_is_blocked.up.sql", "source migration")
	for _, want := range []string{
		"ALTER TABLE issues ADD COLUMN is_blocked TINYINT(1) NOT NULL DEFAULT 0",
		"CREATE INDEX idx_issues_is_blocked ON issues(is_blocked, status)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("0046 CLI migration missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"UPDATE issues",
		"WITH RECURSIVE",
		"directly_blocked",
		"recursively_blocked",
		"parent-child",
	} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("0046 CLI migration contains dead backfill marker %q", forbidden)
		}
	}
}

func TestCLICompatibleMigration0008MatchesRuntimeChildCountersFK(t *testing.T) {
	got := cliCompatibleMigrationSQL("0008_create_child_counters.up.sql", "source migration")
	if want := "CONSTRAINT fk_counter_parent FOREIGN KEY (parent_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE"; !strings.Contains(got, want) {
		t.Fatalf("0008 CLI migration missing %q", want)
	}
}

func TestCLICompatibleMigration0032UsesDirectDropColumn(t *testing.T) {
	got := cliCompatibleMigrationSQL("0032_drop_schema_migrations_applied_at.up.sql", "source migration")
	if want := "ALTER TABLE schema_migrations DROP COLUMN applied_at"; !strings.Contains(got, want) {
		t.Fatalf("0032 CLI migration missing %q", want)
	}
	for _, forbidden := range []string{
		"PREPARE",
		"EXECUTE",
		"DEALLOCATE",
		"@needs_drop",
	} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("0032 CLI migration contains prepared-DDL marker %q", forbidden)
		}
	}
}

func TestCLICompatibleMigration0049UsesDirectLongtextDDL(t *testing.T) {
	got := cliCompatibleMigrationSQL("0049_longtext_large_content_columns.up.sql", "source migration")
	for _, want := range []string{
		"ALTER TABLE issues MODIFY COLUMN description LONGTEXT NOT NULL",
		"MODIFY COLUMN design LONGTEXT NOT NULL",
		"MODIFY COLUMN acceptance_criteria LONGTEXT NOT NULL",
		"MODIFY COLUMN notes LONGTEXT NOT NULL",
		"ALTER TABLE issues MODIFY COLUMN close_reason LONGTEXT DEFAULT ''",
		"ALTER TABLE wisps MODIFY COLUMN description LONGTEXT NOT NULL DEFAULT ''",
		"ALTER TABLE wisps MODIFY COLUMN close_reason LONGTEXT DEFAULT ''",
		"ALTER TABLE comments MODIFY COLUMN text LONGTEXT NOT NULL",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("0049 CLI migration missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"PREPARE",
		"EXECUTE",
		"DEALLOCATE",
		"@issues_needs_fix",
		"@comments_needs_fix",
	} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("0049 CLI migration contains prepared-DDL marker %q", forbidden)
		}
	}
}

func TestCLICompatibleMigration0039PreservesRuntimeChildCountersFK(t *testing.T) {
	got := cliCompatibleMigrationSQL("0039_drop_child_counters_fk.up.sql", "source migration")
	if strings.TrimSpace(got) != "SELECT 1;" {
		t.Fatalf("0039 CLI migration = %q, want SELECT 1", got)
	}
}

func TestAllMigrationsSQLUsesDirectDDLForKnownCLIIncompatibilities(t *testing.T) {
	got := AllMigrationsSQL()
	for _, want := range []string{
		"CONSTRAINT fk_counter_parent FOREIGN KEY (parent_id) REFERENCES issues(id) ON DELETE CASCADE ON UPDATE CASCADE",
		"ALTER TABLE schema_migrations DROP COLUMN applied_at",
		"ALTER TABLE issues MODIFY COLUMN close_reason LONGTEXT DEFAULT ''",
		"ALTER TABLE comments MODIFY COLUMN text LONGTEXT NOT NULL",
		// Trailing semicolons matter: without them these substrings also
		// match the quoted DDL inside the source migrations' SET @sql
		// guards, and the assertion would pass whether or not the direct
		// statement is in the bundle.
		"ALTER TABLE issues ADD COLUMN storage_class VARCHAR(16);",
		"ALTER TABLE wisps ADD COLUMN storage_class VARCHAR(16);",
		"ALTER TABLE wisp_comments MODIFY COLUMN text LONGTEXT NOT NULL;",
		// 0066: same prepared-ALTER shape as 0060, same CLI no-op on 2.2.x.
		"ALTER TABLE bd_events_journal ADD COLUMN actor VARCHAR(255) NOT NULL DEFAULT '';",
		// 0067: two-plane prepared ADD COLUMN, same shape as 0060.
		"ALTER TABLE issues ADD COLUMN current_revision BIGINT NOT NULL DEFAULT 1;",
		"ALTER TABLE wisps ADD COLUMN current_revision BIGINT NOT NULL DEFAULT 1;",
		// 0068: single-plane prepared ADD COLUMN, same shape as 0066 (no
		// wisps twin — issue_versions has none), plus step 7's prepared
		// MODIFY COLUMN (durable_state JSON -> LONGBLOB), same shape as 0065.
		"ALTER TABLE issue_versions ADD COLUMN attribution_status VARCHAR(20) NOT NULL;",
		"ALTER TABLE issue_versions MODIFY COLUMN durable_state LONGBLOB;",
		// 0069: two prepared MODIFY COLUMNs on issue_versions (change_at and
		// removed_at to DATETIME(6)), same shape as 0068's step 7.
		"ALTER TABLE issue_versions MODIFY COLUMN change_at DATETIME(6) NOT NULL;",
		"ALTER TABLE issue_versions MODIFY COLUMN removed_at DATETIME(6);",
		// 0070: two-plane prepared ADD COLUMN, same shape as 0067.
		"ALTER TABLE issues ADD COLUMN participation_generation BIGINT NULL;",
		"ALTER TABLE wisps ADD COLUMN participation_generation BIGINT NULL;",
		// 0071: single-plane prepared ADD COLUMN, same shape as 0068's
		// attribution_status (no wisps twin -- issue_versions has none).
		"ALTER TABLE issue_versions ADD COLUMN removed_restriction VARCHAR(30);",
		// 0073: two-plane prepared ADD COLUMN, same shape as 0067, then the
		// wisps unique index behind a prepared CREATE.
		"ALTER TABLE issues ADD COLUMN arrival_seq BIGINT;",
		"ALTER TABLE wisps ADD COLUMN arrival_seq BIGINT;",
		"CREATE UNIQUE INDEX uk_wisps_arrival_seq ON wisps (arrival_seq);",
		// 0076: two prepared ADD COLUMNs on the table 0066 altered, same
		// shape as 0066 and the same CLI no-op on 2.2.x.
		"ALTER TABLE bd_events_journal ADD COLUMN model_id VARCHAR(255) NOT NULL DEFAULT '';",
		"ALTER TABLE bd_events_journal ADD COLUMN session_id VARCHAR(255) NOT NULL DEFAULT '';",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("AllMigrationsSQL missing direct CLI DDL %q", want)
		}
	}
	for _, forbidden := range []string{
		"COLUMN_NAME = 'applied_at'",
		"ALTER TABLE child_counters DROP FOREIGN KEY fk_counter_parent",
		"@issues_cr_needs_fix",
		"@comments_needs_fix",
		// 0060 guards its ALTERs with PREPARE/EXECUTE for idempotent re-runs
		// on upgraded databases. Only the main series is bundled, so this
		// token can only come from that file's source text.
		"COLUMN_NAME = 'storage_class'",
		// Likewise 0065's guard variable. The generic check that no NEW
		// migration reaches the bundle with a prepared ALTER lives in
		// cli_prepared_ddl.go; these stay as per-migration anchors.
		"@wisp_comments_needs_fix",
		// 0066 guards its ALTER the same way; only its source text carries
		// this probe (the events table's actor column is a bare CREATE).
		"COLUMN_NAME = 'actor'",
		// 0067 guards both planes' ALTERs the same way. Its two guard
		// variables are the per-migration anchors; the probe token would
		// also appear in the ignored twin, which is not bundled.
		"@issues_cr_needs_add",
		"@wisps_cr_needs_add",
		// 0068 guards both of its ALTERs the same way; only its source text
		// carries these probes.
		"@issue_versions_as_needs_add",
		"@issue_versions_ds_needs_retype",
		// 0069 guards both of its MODIFYs the same way.
		"@issue_versions_change_at_needs_widen",
		"@issue_versions_removed_at_needs_widen",
		// 0070 guards both planes' ALTERs the same way, mirroring 0067's pair.
		"@issues_pg_needs_add",
		"@wisps_pg_needs_add",
		// 0071 guards its ALTER the same way; only its source text carries
		// this probe.
		"@issue_versions_rr_needs_add",
		// 0073 guards both planes' ALTERs, and its index, with an
		// INFORMATION_SCHEMA probe; only its source text (and its unbundled
		// ignored twin) carries them.
		"COLUMN_NAME = 'arrival_seq'",
		"INDEX_NAME = 'uk_wisps_arrival_seq'",
		// 0076 guards each of its two ALTERs with its own probe; only its
		// source text (and its unbundled ignored twin) carries them.
		"COLUMN_NAME = 'model_id'",
		"COLUMN_NAME = 'session_id'",
	} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("AllMigrationsSQL contains source prepared-DDL guard %q", forbidden)
		}
	}
}

func TestAllMigrationsSQLAppliesThroughDoltCLIAndRecordsLatestVersion(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "cli-bundle")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create CLI bundle dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	rows := queryDoltCSV(t, dir, `
SELECT COALESCE(MAX(version), 0) AS max_version, COUNT(*) AS version_count
FROM schema_migrations`)
	if len(rows) != 1 {
		t.Fatalf("schema_migrations query returned %d rows, want 1", len(rows))
	}
	want := strconv.Itoa(LatestVersion())
	if got := rows[0]["max_version"]; got != want {
		t.Fatalf("MAX(version) = %s, want %s", got, want)
	}
	if got := rows[0]["version_count"]; got != want {
		t.Fatalf("COUNT(*) = %s, want %s", got, want)
	}

	requireDoltNoRows(t, dir, `
SELECT column_name
FROM information_schema.columns
WHERE table_schema = DATABASE()
  AND table_name = 'schema_migrations'
  AND column_name = 'applied_at'`, "schema_migrations.applied_at")
	requireDoltFKRules(t, dir, "fk_comments_issue", "CASCADE", "CASCADE")
	requireDoltColumnShape(t, dir, "comments", "text", "longtext", "NO")
	requireDoltColumnShape(t, dir, "bd_events_journal", "actor", "varchar(255)", "NO")
	requireDoltColumnShape(t, dir, "bd_events_journal", "model_id", "varchar(255)", "NO")
	requireDoltColumnShape(t, dir, "bd_events_journal", "session_id", "varchar(255)", "NO")
	requireDoltColumnShape(t, dir, "issues", "description", "longtext", "NO")
	requireDoltColumnShape(t, dir, "wisps", "description", "longtext", "NO")
	requireDoltColumnShape(t, dir, "wisps", "no_history", "tinyint(1)", "YES")
	requireDoltColumnShape(t, dir, "wisps", "started_at", "datetime", "YES")
	requireDoltColumnShape(t, dir, "wisps", "wisp_type", "varchar(32)", "YES")
	requireDoltColumnShape(t, dir, "issues", "storage_class", "varchar(16)", "YES")
	requireDoltColumnShape(t, dir, "wisps", "storage_class", "varchar(16)", "YES")
}

func runDoltCommand(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("dolt", args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt %v failed in %s: %v\nOutput: %s", args, dir, err, output)
	}
}

func runDoltSQL(t *testing.T, dir, query string) {
	t.Helper()
	sqlFile := filepath.Join(t.TempDir(), "migration-bundle.sql")
	if err := os.WriteFile(sqlFile, []byte(query), 0o644); err != nil {
		t.Fatalf("write dolt sql file: %v", err)
	}
	runDoltCommand(t, dir, "sql", "-f", sqlFile)
}

// runDoltSQLExpectingError runs query the same way runDoltSQL does but returns
// the error instead of failing the test, so a caller can assert that a
// statement really is rejected.
func runDoltSQLExpectingError(t *testing.T, dir, query string) error {
	t.Helper()
	sqlFile := filepath.Join(t.TempDir(), "migration-bundle.sql")
	if err := os.WriteFile(sqlFile, []byte(query), 0o644); err != nil {
		t.Fatalf("write dolt sql file: %v", err)
	}
	cmd := exec.Command("dolt", "sql", "-f", sqlFile)
	cmd.Dir = dir
	_, err := cmd.CombinedOutput()
	return err
}

func queryDoltCSV(t *testing.T, dir, query string) []map[string]string {
	t.Helper()
	cmd := exec.Command("dolt", "sql", "-q", query, "-r", "csv")
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dolt sql query failed in %s: %v\nQuery: %s\nOutput: %s", dir, err, query, output)
	}
	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return nil
	}
	records, err := csv.NewReader(strings.NewReader(trimmed)).ReadAll()
	if err != nil {
		t.Fatalf("parse dolt CSV output: %v\nRaw: %s", err, output)
	}
	if len(records) < 2 {
		return nil
	}
	headers := records[0]
	rows := make([]map[string]string, 0, len(records)-1)
	for _, record := range records[1:] {
		row := make(map[string]string, len(headers))
		for i, header := range headers {
			if i < len(record) {
				row[header] = record[i]
			}
		}
		rows = append(rows, row)
	}
	return rows
}

func requireDoltNoRows(t *testing.T, dir, query, subject string) {
	t.Helper()
	if rows := queryDoltCSV(t, dir, query); len(rows) != 0 {
		t.Fatalf("%s query returned %d rows, want none: %v", subject, len(rows), rows)
	}
}

func requireDoltCount(t *testing.T, dir, query, want string) {
	t.Helper()
	rows := queryDoltCSV(t, dir, query)
	if len(rows) != 1 {
		t.Fatalf("count query returned %d rows, want 1: %v", len(rows), rows)
	}
	if got := rows[0]["c"]; got != want {
		t.Fatalf("count query returned %s, want %s\nQuery: %s", got, want, query)
	}
}

func requireDoltFKRules(t *testing.T, dir, constraintName, wantUpdate, wantDelete string) {
	t.Helper()
	rows := queryDoltCSV(t, dir, fmt.Sprintf(`
SELECT update_rule AS update_rule, delete_rule AS delete_rule
FROM information_schema.referential_constraints
WHERE constraint_schema = DATABASE()
  AND constraint_name = %s`, doltSQLString(constraintName)))
	if len(rows) != 1 {
		t.Fatalf("%s FK query returned %d rows, want 1: %v", constraintName, len(rows), rows)
	}
	if got := rows[0]["update_rule"]; got != wantUpdate {
		t.Fatalf("%s UPDATE_RULE = %s, want %s", constraintName, got, wantUpdate)
	}
	if got := rows[0]["delete_rule"]; got != wantDelete {
		t.Fatalf("%s DELETE_RULE = %s, want %s", constraintName, got, wantDelete)
	}
}

func requireDoltColumnShape(t *testing.T, dir, tableName, columnName, wantType, wantNullable string) {
	t.Helper()
	rows := queryDoltCSV(t, dir, fmt.Sprintf(`
SELECT column_type AS column_type, is_nullable AS is_nullable
FROM information_schema.columns
WHERE table_schema = DATABASE()
  AND table_name = %s
  AND column_name = %s`, doltSQLString(tableName), doltSQLString(columnName)))
	if len(rows) != 1 {
		t.Fatalf("%s.%s column query returned %d rows, want 1: %v", tableName, columnName, len(rows), rows)
	}
	if got := rows[0]["column_type"]; got != wantType {
		t.Fatalf("%s.%s COLUMN_TYPE = %s, want %s", tableName, columnName, got, wantType)
	}
	if got := rows[0]["is_nullable"]; got != wantNullable {
		t.Fatalf("%s.%s IS_NULLABLE = %s, want %s", tableName, columnName, got, wantNullable)
	}
}

func doltSQLString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func TestStageSchemaTablesSkipsIgnoredTables(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`(?s)SELECT s\.table_name, s\.staged\s+FROM dolt_status s\s+WHERE NOT EXISTS`).
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}).
			AddRow("schema_migrations", false))
	mock.ExpectQuery(`(?s)SELECT t\.TABLE_NAME\s+FROM INFORMATION_SCHEMA\.TABLES t\s+WHERE .*NOT EXISTS`).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME"}).
			AddRow("schema_migrations"))
	mock.ExpectQuery(`CALL DOLT_ADD\('-f', \?\)`).
		WithArgs("schema_migrations").
		WillReturnRows(sqlmock.NewRows([]string{"status"}))

	staged, err := stageSchemaTables(context.Background(), db, map[string]dirtyTableState{})
	if err != nil {
		t.Fatalf("stageSchemaTables: %v", err)
	}
	if !staged {
		t.Fatal("stageSchemaTables staged = false, want true")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestUnstageIgnoredTablesResetsExistingIgnoredTables(t *testing.T) {
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`(?s)SELECT s\.table_name, s\.staged\s+FROM dolt_status s\s+WHERE EXISTS`).
		WillReturnRows(sqlmock.NewRows([]string{"table_name", "staged"}).
			AddRow("ignored_schema_migrations", true).
			AddRow("wisp_dependencies", true).
			AddRow("wisps", false))
	mock.ExpectQuery(`CALL DOLT_RESET\(\?\)`).
		WithArgs("ignored_schema_migrations").
		WillReturnRows(sqlmock.NewRows([]string{"status"}))
	mock.ExpectQuery(`CALL DOLT_RESET\(\?\)`).
		WithArgs("wisp_dependencies").
		WillReturnRows(sqlmock.NewRows([]string{"status"}))

	if err := unstageIgnoredTables(context.Background(), db); err != nil {
		t.Fatalf("unstageIgnoredTables: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// showColumnsRows builds a SHOW COLUMNS result with one row per supplied field
// name, mirroring the Field/Type/Null/Key/Default/Extra shape Dolt returns.
func showColumnsRows(fields ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"Field", "Type", "Null", "Key", "Default", "Extra"})
	for _, f := range fields {
		rows.AddRow(f, "char(64)", "YES", "", nil, "")
	}
	return rows
}

func TestHasContentHashColumnUsesShowColumns(t *testing.T) {
	t.Run("column present", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SHOW COLUMNS FROM schema_migrations LIKE 'content_hash'`).
			WillReturnRows(showColumnsRows("content_hash"))

		has, err := mainSource.hasContentHashColumn(context.Background(), db)
		if err != nil {
			t.Fatalf("hasContentHashColumn: %v", err)
		}
		if !has {
			t.Fatal("has = false, want true when SHOW COLUMNS returns the column")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet sql expectations: %v", err)
		}
	})

	t.Run("column absent", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer db.Close()
		mock.ExpectQuery(`SHOW COLUMNS FROM schema_migrations`).
			WillReturnRows(showColumnsRows())

		has, err := mainSource.hasContentHashColumn(context.Background(), db)
		if err != nil {
			t.Fatalf("hasContentHashColumn: %v", err)
		}
		if has {
			t.Fatal("has = true, want false when SHOW COLUMNS returns no rows")
		}
	})

	t.Run("missing table reports false without error", func(t *testing.T) {
		// The old INFORMATION_SCHEMA probe returned count 0 for an absent table;
		// SHOW COLUMNS errors with 1146 instead. That error must be swallowed so a
		// not-yet-created cursor table still reports "no content_hash column".
		db, mock, _ := sqlmock.New()
		defer db.Close()
		mock.ExpectQuery(`SHOW COLUMNS FROM schema_migrations`).
			WillReturnError(errors.New("Error 1146: Table 'beads.schema_migrations' doesn't exist"))

		has, err := mainSource.hasContentHashColumn(context.Background(), db)
		if err != nil {
			t.Fatalf("hasContentHashColumn returned error for missing table, want nil: %v", err)
		}
		if has {
			t.Fatal("has = true, want false for a missing cursor table")
		}
	})

	t.Run("non-matching field is rejected", func(t *testing.T) {
		// '_' is a LIKE single-char wildcard, so 'contentXhash' could slip past
		// the server-side filter; the exact Field comparison must reject it.
		db, mock, _ := sqlmock.New()
		defer db.Close()
		mock.ExpectQuery(`SHOW COLUMNS FROM schema_migrations`).
			WillReturnRows(showColumnsRows("contentXhash"))

		has, err := mainSource.hasContentHashColumn(context.Background(), db)
		if err != nil {
			t.Fatalf("hasContentHashColumn: %v", err)
		}
		if has {
			t.Fatal("has = true, want false for a column that only matches the LIKE wildcard")
		}
	})

	t.Run("propagates unexpected errors", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer db.Close()
		mock.ExpectQuery(`SHOW COLUMNS FROM schema_migrations`).
			WillReturnError(errors.New("connection refused"))

		if _, err := mainSource.hasContentHashColumn(context.Background(), db); err == nil {
			t.Fatal("expected unexpected error to propagate, got nil")
		}
	})
}

// TestHasContentHashColumnMatchesInformationSchemaOnDolt proves on a real Dolt
// database that the SHOW COLUMNS probe returns the same answer as the retired
// INFORMATION_SCHEMA.COLUMNS probe, in both the present and absent states.
func TestHasContentHashColumnMatchesInformationSchemaOnDolt(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "content-hash-probe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create probe dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")

	const table = "schema_migrations"

	// The retired probe: COUNT(*) over INFORMATION_SCHEMA.COLUMNS.
	infoSchemaHas := func() bool {
		rows := queryDoltCSV(t, dir, fmt.Sprintf(`
SELECT COUNT(*) AS cnt
FROM INFORMATION_SCHEMA.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '%s' AND COLUMN_NAME = 'content_hash'`, table))
		return len(rows) == 1 && rows[0]["cnt"] == "1"
	}
	// The new probe: SHOW COLUMNS ... LIKE, matching the Field name exactly.
	showColumnsHas := func() bool {
		rows := queryDoltCSV(t, dir, fmt.Sprintf("SHOW COLUMNS FROM %s LIKE 'content_hash'", table))
		for _, r := range rows {
			for _, v := range r {
				if v == "content_hash" {
					return true
				}
			}
		}
		return false
	}

	// State 1: cursor table carries content_hash (matches bootstrapSQL).
	runDoltSQL(t, dir, fmt.Sprintf(
		"CREATE TABLE %s (version INT PRIMARY KEY, applied_at DATETIME, content_hash CHAR(64))", table))
	if !showColumnsHas() {
		t.Fatal("SHOW COLUMNS reported no content_hash on a table that has it")
	}
	if got, want := showColumnsHas(), infoSchemaHas(); got != want {
		t.Fatalf("with content_hash: SHOW COLUMNS=%v, INFORMATION_SCHEMA=%v", got, want)
	}

	// State 2: same table without content_hash.
	runDoltSQL(t, dir, fmt.Sprintf("ALTER TABLE %s DROP COLUMN content_hash", table))
	if showColumnsHas() {
		t.Fatal("SHOW COLUMNS reported content_hash on a table that lacks it")
	}
	if got, want := showColumnsHas(), infoSchemaHas(); got != want {
		t.Fatalf("without content_hash: SHOW COLUMNS=%v, INFORMATION_SCHEMA=%v", got, want)
	}
}

type mockDB struct{}

func (m *mockDB) ExecContext(_ context.Context, _ string, _ ...any) (sql.Result, error) {
	return nil, nil
}

func (m *mockDB) QueryContext(_ context.Context, _ string, _ ...any) (*sql.Rows, error) {
	panic("not called")
}

func (m *mockDB) QueryRowContext(_ context.Context, _ string, _ ...any) *sql.Row {
	panic("not called")
}

// wispsAbsentDB extends mockDB's blind-success ExecContext / panicking
// QueryContext with TWO answerable QueryRowContext queries, same pattern:
// the ignored/7 and ignored/15 pre-migration repairs (both dispatch to
// ensureWispIsBlockedForRecompute) each probe whether wisps exists before
// touching it, and *sql.Row has no public constructor outside a real
// database/sql driver -- mockDB itself cannot fake a scan result. A small
// embedded sqlmock answers exactly those two queries with "table absent"
// (0), so the repair takes its early no-op branch on both firings; any
// OTHER QueryRowContext this pass might issue still surfaces loudly, via
// sqlmock's own unmet/unexpected-call error rather than a silent success.
// QueryContext answers the {ignored_schema_migrations, 31} repair's lookup of
// main 0062's drop commit the same way: no such commit, so the pre-upgrade
// events restore finds no source and changes nothing.
type wispsAbsentDB struct {
	mockDB
	real *sql.DB
}

func newWispsAbsentDB(t *testing.T) *wispsAbsentDB {
	t.Helper()
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// Registered twice, once per firing of the {ignored_schema_migrations, 7}
	// and {ignored_schema_migrations, 15} repairs; go-sqlmock v1.5.2 predates
	// ExpectedQuery.Times, so the same expectation is set up twice instead of
	// asking for a repeat count.
	for i := 0; i < 2; i++ {
		mock.ExpectQuery(`(?s)SELECT COUNT\(\*\) FROM INFORMATION_SCHEMA\.TABLES.*TABLE_NAME = \?`).
			WithArgs("wisps").
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	}
	mock.ExpectQuery(`SELECT commit_hash FROM dolt_log WHERE message = \?`).
		WithArgs(eventsFlipDropCommitMessage).
		WillReturnRows(sqlmock.NewRows([]string{"commit_hash"}))
	// The {ignored_schema_migrations, 32} repair's owed-key probe (no metadata
	// table at HEAD, so no repair is owed) and its wisp-only recompute, which
	// finds no wisps table.
	mock.ExpectQuery(`SHOW TABLES AS OF 'HEAD' LIKE 'metadata'`).
		WillReturnRows(sqlmock.NewRows([]string{"Tables_in_beads"}))
	mock.ExpectQuery(`SELECT id FROM wisps`).
		WillReturnError(errors.New("Error 1146: table not found: wisps"))
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("wispsAbsentDB: unmet sql expectations: %v", err)
		}
	})
	return &wispsAbsentDB{real: db}
}

func (w *wispsAbsentDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return w.real.QueryRowContext(ctx, query, args...)
}

func (w *wispsAbsentDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return w.real.QueryContext(ctx, query, args...)
}

func TestRunMigrationsStderrOutput(t *testing.T) {
	var buf bytes.Buffer
	orig := stderr
	stderr = &buf
	defer func() { stderr = orig }()

	// mockDB.QueryRowContext panics, so stub issueRowCounter (be-8ja's
	// large-rig check, which now runs unconditionally at the top of
	// runMigrations) to report a small rig — no warning line, so this test's
	// line-count assertion stays scoped to the per-migration progress lines.
	origCounter := issueRowCounter
	issueRowCounter = func(context.Context, DBConn) (int64, error) { return 0, nil }
	defer func() { issueRowCounter = origCounter }()
	stubUpdatedAtGuard(t)

	// Bounded below migration 40: migrations 40/41 carry preMigrationRepairs and
	// CALL DOLT_* bodies that issue real queries via mockDB.QueryRowContext /
	// QueryContext, and the repairs at 47 and 53 issue real INFORMATION_SCHEMA
	// probes (see TestPreMigrationRepairScopedToMain0047 /
	// TestPreMigrationRepairScopedToMain0053) — none of which the panic-stub mock
	// supports. This test only exercises the stderr lines, not the repair or
	// proc-drain paths.
	n, err := runMigrations(context.Background(), &mockDB{}, mainSource, 0, 39, false)
	if err != nil {
		t.Fatalf("runMigrations: %v", err)
	}
	if n == 0 {
		t.Fatal("expected at least one migration to run")
	}

	got := buf.String()
	if !strings.Contains(got, "Applying migration ") {
		t.Errorf("expected stderr to contain 'Applying migration ', got: %q", got)
	}
	if !strings.Contains(got, "  done (") {
		t.Errorf("expected stderr to contain a '  done (Ns)' timing line, got: %q", got)
	}
	// One "Applying" line + one "done" line per migration.
	lines := strings.Split(strings.TrimRight(got, "\n"), "\n")
	if len(lines) != 2*n {
		t.Errorf("expected %d stderr lines (2 per migration), got %d", 2*n, len(lines))
	}
}

// TestRunMigrationsUsesProvidedSource verifies that runMigrations operates on
// the supplied migrationSource rather than always falling back to mainSource.
// Regression test for the bug where ignoredSource.migrate() silently ran main
// migrations and left ignored_schema_migrations empty (no wisp tables).
func TestRunMigrationsUsesProvidedSource(t *testing.T) {
	orig := stderr
	stderr = &bytes.Buffer{}
	defer func() { stderr = orig }()

	// Stub the large-rig row counter for the same reason as
	// TestRunMigrationsStderrOutput: mockDB.QueryRowContext panics.
	origCounter := issueRowCounter
	issueRowCounter = func(context.Context, DBConn) (int64, error) { return 0, nil }
	defer func() { issueRowCounter = origCounter }()
	stubUpdatedAtGuard(t)

	// Bounded below migration 40 for the same reason as
	// TestRunMigrationsStderrOutput: mockDB can't answer the queries the
	// preMigrationRepairs at versions 40/41/47/53 (and 40/41's CALL DOLT_*
	// bodies) issue on the pinned connection.
	main, err := runMigrations(context.Background(), &mockDB{}, mainSource, 0, 39, false)
	if err != nil {
		t.Fatalf("runMigrations(mainSource): %v", err)
	}
	// Same upTo cap as the mainSource call: the source-threading regression
	// this test guards (hardcoding mainSource) is only detectable when both
	// calls share a bound, so their counts collapse to equal under the bug.
	// ignoredSource has 24 migrations, so 39 is a no-op on correct behavior.
	// A shared bound below 15 would dodge the ignored/15 repair too, but main
	// and ignored both number their first 14 files contiguously (1..14, no
	// gaps in either series), so any bound < 15 gives main==ignored and would
	// fail this test's own regression check for an unrelated reason.
	// wispsAbsentDB answers both the {ignored_schema_migrations, 7} and
	// {..., 15} repairs' probes (ensureWispIsBlockedForRecompute dispatches
	// at both), the {..., 31} repair's drop-commit lookup and the {..., 32}
	// repair's owed-key probe instead of dodging them.
	ignored, err := runMigrations(context.Background(), newWispsAbsentDB(t), ignoredSource, 0, 39, false)
	if err != nil {
		t.Fatalf("runMigrations(ignoredSource): %v", err)
	}
	if main == 0 || ignored == 0 {
		t.Fatalf("expected non-zero counts; main=%d ignored=%d", main, ignored)
	}
	if main == ignored {
		t.Errorf("runMigrations ignored its source argument: main and ignored both returned %d", main)
	}
}

// TestRunMigrationsLargeRigNoticeOnlyOnMainSource pins the round-2 review
// fix: MigrateUp calls runMigrations once for mainSource and once for
// ignoredSource in the same pass (schema.go's MigrateUp). Without gating the
// large-rig notice to the main-source pass, a large rig with pending
// migrations in both sources would print the "one-shot" warning twice (and
// issue the COUNT(*) query twice). The notice must fire on the mainSource
// call and stay silent on the ignoredSource call.
func TestRunMigrationsLargeRigNoticeOnlyOnMainSource(t *testing.T) {
	origCounter := issueRowCounter
	issueRowCounter = func(context.Context, DBConn) (int64, error) { return 49_187, nil }
	defer func() { issueRowCounter = origCounter }()
	stubUpdatedAtGuard(t)

	var mainBuf bytes.Buffer
	orig := stderr
	stderr = &mainBuf
	// Bounded below migration 40 for the same reason as
	// TestRunMigrationsStderrOutput: the panic-stub mock can't answer the
	// queries versions 40/41/47/53 issue on the pinned connection.
	if _, err := runMigrations(context.Background(), &mockDB{}, mainSource, 0, 39, false); err != nil {
		stderr = orig
		t.Fatalf("runMigrations(mainSource): %v", err)
	}
	if !strings.Contains(mainBuf.String(), "Large rig detected") {
		stderr = orig
		t.Errorf("expected mainSource pass to emit the large-rig notice; got: %q", mainBuf.String())
	}

	var ignoredBuf bytes.Buffer
	stderr = &ignoredBuf
	// This assertion (no large-rig notice on the ignored-source pass) does
	// not depend on applying every ignored migration, so bound below the
	// {ignored_schema_migrations, 7} repair rather than answering it (7, not
	// 15: ensureWispIsBlockedForRecompute now dispatches at both versions).
	_, err := runMigrations(context.Background(), &mockDB{}, ignoredSource, 0, 6, false)
	stderr = orig
	if err != nil {
		t.Fatalf("runMigrations(ignoredSource): %v", err)
	}
	if strings.Contains(ignoredBuf.String(), "Large rig detected") {
		t.Errorf("expected ignoredSource pass to stay silent on the large-rig notice (main-source pass already warned); got: %q", ignoredBuf.String())
	}
}

func TestIgnoredMigration0017AddsWispsDeferUntilIndexThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "wisps-defer-until-index")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create wisps defer_until index dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())

	migrationSQL, err := fs.ReadFile(ignoredSource.files, "migrations/ignored/0017_add_wisps_defer_until_index.up.sql")
	if err != nil {
		t.Fatalf("read ignored 0017 up migration: %v", err)
	}
	const indexCountQuery = `SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps' AND INDEX_NAME = 'idx_wisps_defer_until'`

	runDoltSQL(t, dir, string(migrationSQL))
	requireDoltCount(t, dir, indexCountQuery, "1")

	// Idempotent: re-applying must not error or duplicate the index.
	runDoltSQL(t, dir, string(migrationSQL))
	requireDoltCount(t, dir, indexCountQuery, "1")
}

func TestIgnoredMigration0017NoopsWithoutWispsTableThroughDoltCLI(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "wisps-defer-until-index-no-wisps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create no-wisps dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")
	runDoltSQL(t, dir, AllMigrationsSQL())
	runDoltSQL(t, dir, `
DROP TABLE IF EXISTS wisp_child_counters;
DROP TABLE IF EXISTS wisp_comments;
DROP TABLE IF EXISTS wisp_events;
DROP TABLE IF EXISTS wisp_dependencies;
DROP TABLE IF EXISTS wisp_labels;
DROP TABLE IF EXISTS wisps;
`)

	migrationSQL, err := fs.ReadFile(ignoredSource.files, "migrations/ignored/0017_add_wisps_defer_until_index.up.sql")
	if err != nil {
		t.Fatalf("read ignored 0017 up migration: %v", err)
	}
	runDoltSQL(t, dir, string(migrationSQL))
	requireDoltCount(t, dir,
		`SELECT COUNT(*) AS c FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'wisps'`, "0")
}

// TestShowTableExistsMatchesInformationSchemaOnDolt proves the per-open table
// probe (the unfiltered SHOW TABLES listing, names compared case-insensitively)
// agrees with the INFORMATION_SCHEMA.TABLES count it replaced, on a real Dolt.
// It covers every table the open path probes — both cursor tables, the
// sentinel and floored-sentinel tables, the column sentinel's carrier and the
// untrack scratch table — under bd's own dolt_ignore patterns, so all but
// schema_migrations live only in the working set. It also covers a name whose
// '_' LIKE-matches a different table, and a table stored in another case: Dolt
// resolves and counts table names case-insensitively there, but its SHOW
// TABLES LIKE filter does not.
func TestShowTableExistsMatchesInformationSchemaOnDolt(t *testing.T) {
	testutil.RequireDoltBinary(t)

	dir := filepath.Join(t.TempDir(), "show-tables-probe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create probe dir: %v", err)
	}
	runDoltCommand(t, dir, "init", "--name", "test", "--email", "test@example.com")

	infoSchemaHas := func(table string) bool {
		rows := queryDoltCSV(t, dir, fmt.Sprintf(`
SELECT COUNT(*) AS cnt
FROM INFORMATION_SCHEMA.TABLES
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '%s'`, table))
		return len(rows) == 1 && rows[0]["cnt"] == "1"
	}
	// The same listing and comparison showTableExists makes.
	showTablesHas := func(table string) bool {
		for _, r := range queryDoltCSV(t, dir, "SHOW TABLES") {
			for _, v := range r {
				if strings.EqualFold(v, table) {
					return true
				}
			}
		}
		return false
	}
	agree := func(state, table string, want bool) {
		t.Helper()
		if got := showTablesHas(table); got != want {
			t.Fatalf("%s: SHOW TABLES reported %s present=%v, want %v", state, table, got, want)
		}
		if got := infoSchemaHas(table); got != want {
			t.Fatalf("%s: INFORMATION_SCHEMA reported %s present=%v, want %v", state, table, got, want)
		}
	}

	probed := []string{mainSource.cursorTable, ignoredSource.cursorTable, ignoredCursorUntrackTempTable}
	probed = append(probed, ignoredSource.sentinelTables...)
	for _, st := range ignoredSource.sentinelFlooredTables {
		probed = append(probed, st.table)
	}
	for _, sc := range ignoredSource.sentinelColumns {
		probed = append(probed, sc.table)
	}

	for _, table := range probed {
		agree("empty database", table, false)
	}

	for _, pattern := range doltIgnorePatterns {
		runDoltSQL(t, dir, fmt.Sprintf("REPLACE INTO dolt_ignore VALUES ('%s', true)", pattern))
	}
	for _, gated := range versionGatedDoltIgnorePatterns {
		runDoltSQL(t, dir, fmt.Sprintf("REPLACE INTO dolt_ignore VALUES ('%s', true)", gated.pattern))
	}
	runDoltSQL(t, dir, "CREATE TABLE "+mainSource.cursorTable+" (version INT PRIMARY KEY)")
	runDoltSQL(t, dir, "CALL DOLT_COMMIT('-Am', 'committed cursor')")
	for _, table := range probed {
		if table == mainSource.cursorTable || table == ignoredCursorUntrackTempTable {
			continue
		}
		runDoltSQL(t, dir, "CREATE TABLE "+table+" (id VARCHAR(64) PRIMARY KEY)")
	}
	requireDoltNoRows(t, dir, "SELECT table_name FROM dolt_status", "dolt_status after creating only dolt_ignored tables")
	for _, table := range probed {
		agree("migrated shape, dolt_ignored tables in the working set", table, table != ignoredCursorUntrackTempTable)
	}

	// 'schemaxmigrations' LIKE-matches 'schema_migrations'; only the name
	// comparison keeps it from reading as the cursor table once that is gone.
	runDoltSQL(t, dir, "CREATE TABLE schemaxmigrations (id INT PRIMARY KEY)")
	runDoltSQL(t, dir, "DROP TABLE "+mainSource.cursorTable)
	agree("LIKE wildcard lookalike", mainSource.cursorTable, false)

	// A table stored in another case is the same table to Dolt.
	runDoltSQL(t, dir, "RENAME TABLE bd_events_seq TO bd_events_seq_case")
	runDoltSQL(t, dir, "RENAME TABLE bd_events_seq_case TO BD_EVENTS_SEQ")
	agree("table stored in another case", "bd_events_seq", true)
}
