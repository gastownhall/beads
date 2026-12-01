package schema

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// The #8392 open-time term: a clone whose cursors are already past 0053 never
// runs the pre-0053 repair, so migrationWorkNeeded (and alreadyConverged,
// which inherits it) must itself report a clone-local wisps table lacking
// no_history or started_at. These tests pin the term's verdicts and its cost:
// the schemata count, SHOW TABLES and SHOW COLUMNS FROM wisps only, never an
// INFORMATION_SCHEMA.COLUMNS/TABLES scan, and no SHOW COLUMNS on an absent
// table (be-bv7x).

// noInformationSchemaScanMatcher refuses INFORMATION_SCHEMA.COLUMNS and
// INFORMATION_SCHEMA.TABLES (Dolt answers them by scanning every database on
// the server) and otherwise matches expectations as regular expressions, as
// sqlmock does by default.
var noInformationSchemaScanMatcher = sqlmock.QueryMatcherFunc(func(expected, actual string) error {
	upper := strings.ToUpper(actual)
	for _, banned := range []string{"INFORMATION_SCHEMA.COLUMNS", "INFORMATION_SCHEMA.TABLES"} {
		if strings.Contains(upper, banned) {
			return fmt.Errorf("query reads %s on the per-open path: %s", banned, actual)
		}
	}
	return sqlmock.QueryMatcherRegexp.Match(expected, actual)
})

func newNoInformationSchemaScanMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	failOnSwallowedAdvisory(t)
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(noInformationSchemaScanMatcher))
	if err != nil {
		t.Fatalf("create sql mock: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db, mock
}

// expectMigrationWorkNeededBeforeWisps mocks every migrationWorkNeeded term
// ahead of the wisps late-column probe on a database that needs nothing
// else: both cursors at latest, both content_hash columns present, no
// custom-status/type backfill pending.
func expectMigrationWorkNeededBeforeWisps(mock sqlmock.Sqlmock) {
	expectCursorProbe(mock, "schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations", "version", LatestVersion())
	expectCursorProbe(mock, "ignored_schema_migrations", true)
	expectScalar(mock, "SELECT COALESCE(MAX(version), 0) FROM ignored_schema_migrations", "version", LatestIgnoredVersion())
	expectIgnoredSentinelProbes(mock, true)
	expectContentHashColumnExists(mock)
	expectContentHashColumnExists(mock)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_types", "count", 1)
	expectScalar(mock, "SELECT COUNT(*) FROM custom_statuses", "count", 1)
}

// expectWispsShapeProbe mocks the wisps late-column probe: the schemata
// count and SHOW TABLES, then, only when wisps exists, one unfiltered SHOW
// COLUMNS FROM wisps listing columns (plus an unrelated id column, so a probe
// that took any row as presence fails).
func expectWispsShapeProbe(mock sqlmock.Sqlmock, exists bool, columns ...string) {
	expectCursorProbe(mock, "wisps", exists)
	if !exists {
		return
	}
	mock.ExpectQuery("^SHOW COLUMNS FROM wisps$").
		WillReturnRows(showColumnsRows(append([]string{"id"}, columns...)...))
}

func TestMigrationWorkNeededReportsWispsLateColumnDrift(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exists  bool
		columns []string
		want    bool
	}{
		{name: "started_at missing", exists: true, columns: []string{"no_history"}, want: true},
		{name: "no_history missing", exists: true, columns: []string{"started_at"}, want: true},
		{name: "both missing", exists: true, want: true},
		{name: "both present", exists: true, columns: []string{"no_history", "started_at"}, want: false},
		{name: "names compare case-insensitively", exists: true, columns: []string{"NO_HISTORY", "Started_At"}, want: false},
		// No SHOW COLUMNS is expected: one sent to an absent table would be
		// an unexpected statement and fail the call.
		{name: "wisps absent", exists: false, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newNoInformationSchemaScanMockDB(t)
			expectMigrationWorkNeededBeforeWisps(mock)
			expectWispsShapeProbe(mock, tc.exists, tc.columns...)

			needed, err := migrationWorkNeeded(context.Background(), db)
			if err != nil {
				t.Fatalf("migrationWorkNeeded: %v", err)
			}
			if needed != tc.want {
				t.Fatalf("migrationWorkNeeded = %v, want %v (wisps exists=%v, columns %v)", needed, tc.want, tc.exists, tc.columns)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

func TestMigrationWorkNeededPropagatesWispsProbeErrors(t *testing.T) {
	boom := errors.New("probe failed")
	for _, tc := range []struct {
		name   string
		expect func(sqlmock.Sqlmock)
	}{
		{name: "SHOW TABLES fails", expect: func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
				WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			mock.ExpectQuery("^SHOW TABLES$").WillReturnError(boom)
		}},
		{name: "SHOW COLUMNS fails", expect: func(mock sqlmock.Sqlmock) {
			expectCursorProbe(mock, "wisps", true)
			mock.ExpectQuery("^SHOW COLUMNS FROM wisps$").WillReturnError(boom)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newNoInformationSchemaScanMockDB(t)
			expectMigrationWorkNeededBeforeWisps(mock)
			tc.expect(mock)

			_, err := migrationWorkNeeded(context.Background(), db)
			if !errors.Is(err, boom) {
				t.Fatalf("migrationWorkNeeded error = %v, want the wisps probe failure", err)
			}
		})
	}
}

// TestAlreadyConvergedDeclinesOnWispsLateColumnDrift: the lock-free fast path
// inherits the term, so a drifted clone takes the locked path, where the
// heal runs. With the columns present the fast path still succeeds, and in
// both cases it reads no INFORMATION_SCHEMA.COLUMNS/TABLES.
func TestAlreadyConvergedDeclinesOnWispsLateColumnDrift(t *testing.T) {
	t.Run("drifted", func(t *testing.T) {
		db, mock := newNoInformationSchemaScanMockDB(t)
		expectCurrentDatabase(mock, "testdb")
		expectMigrationWorkNeededBeforeWisps(mock)
		expectWispsShapeProbe(mock, true, "no_history")

		converged, err := alreadyConverged(context.Background(), db, "testdb", nil)
		if err != nil {
			t.Fatalf("alreadyConverged: %v", err)
		}
		if converged {
			t.Fatal("alreadyConverged = true with wisps lacking started_at, want false so the locked pass heals it")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})

	t.Run("healthy", func(t *testing.T) {
		db, mock := newNoInformationSchemaScanMockDB(t)
		expectCurrentDatabase(mock, "testdb")
		expectMigrationWorkNeededBeforeWisps(mock)
		expectWispsShapeProbe(mock, true, "no_history", "started_at")
		expectDoltIgnoreRead(mock, unqualifiedDoltIgnore, seededIgnorePatterns(LatestVersion()))
		expectIgnoredCursorGate(mock, "", false, nil, false)
		expectMigrationLockProbe(mock, "testdb", 1)

		converged, err := alreadyConverged(context.Background(), db, "testdb", nil)
		if err != nil {
			t.Fatalf("alreadyConverged: %v", err)
		}
		if !converged {
			t.Fatal("alreadyConverged = false on a store whose wisps has both late columns, want true")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet SQL expectations: %v", err)
		}
	})
}

// TestHealWispsLateColumnsAltersOnlyWhatIsMissing pins the heal's writes: one
// ALTER per missing column, in list order, with the 0023/0027 definition,
// and none when both columns are present or wisps is absent. It also pins
// the heal's one log line, its only trace (the pass just counts it, and no
// commit records an ignored table's ALTER): it names exactly the columns it
// adds, and a heal with nothing to add logs nothing.
func TestHealWispsLateColumnsAltersOnlyWhatIsMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exists  bool
		columns []string
		alters  []string
		logged  string
	}{
		{name: "both missing", exists: true, alters: []string{
			"ALTER TABLE wisps ADD COLUMN no_history TINYINT(1) DEFAULT 0",
			"ALTER TABLE wisps ADD COLUMN started_at DATETIME",
		}, logged: "no_history, started_at"},
		{name: "started_at missing", exists: true, columns: []string{"no_history"}, alters: []string{
			"ALTER TABLE wisps ADD COLUMN started_at DATETIME",
		}, logged: "started_at"},
		{name: "no_history missing", exists: true, columns: []string{"started_at"}, alters: []string{
			"ALTER TABLE wisps ADD COLUMN no_history TINYINT(1) DEFAULT 0",
		}, logged: "no_history"},
		{name: "both present", exists: true, columns: []string{"no_history", "started_at"}},
		{name: "wisps absent", exists: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			db, mock := newNoInformationSchemaScanMockDB(t)
			expectWispsShapeProbe(mock, tc.exists, tc.columns...)
			for _, alter := range tc.alters {
				mock.ExpectExec("^" + regexp.QuoteMeta(alter) + "$").
					WillReturnResult(sqlmock.NewResult(0, 0))
			}

			healed, err := healWispsLateColumns(context.Background(), db)
			if err != nil {
				t.Fatalf("healWispsLateColumns: %v", err)
			}
			if want := len(tc.alters) > 0; healed != want {
				t.Fatalf("healWispsLateColumns = %v, want %v", healed, want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
			wantLog := ""
			if tc.logged != "" {
				wantLog = "schema: wisps on this clone lacks " + tc.logged +
					" (its schema cursor arrived past 0053); adding (gastownhall/beads#8392)\n"
			}
			if got := logged.String(); got != wantLog {
				t.Fatalf("healWispsLateColumns logged %q, want %q", got, wantLog)
			}
		})
	}
}

func TestHealWispsLateColumnsNamesTheColumnItFailedOn(t *testing.T) {
	db, mock := newNoInformationSchemaScanMockDB(t)
	expectWispsShapeProbe(mock, true, "no_history")
	boom := errors.New("alter refused")
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE wisps ADD COLUMN started_at DATETIME")).WillReturnError(boom)

	_, err := healWispsLateColumns(context.Background(), db)
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "healing wisps.started_at at open") {
		t.Fatalf("healWispsLateColumns error = %v, want the ALTER failure naming wisps.started_at", err)
	}
}
